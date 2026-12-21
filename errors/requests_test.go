package errors

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const truncatedSuffix = "...[truncated]"

func TestHTTPRequestToStr(t *testing.T) {
	t.Parallel()

	const body = "hello body"
	const target = "https://tokenuser:hunter2@example.com/path?sig=secret-sig"
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer secret-token")
	r.Header.Set("Proxy-Authorization", "Basic secret-proxy")
	r.Header.Set("Cookie", "session=secret-cookie")
	r.Header["x-api-key"] = []string{"secret-key"}
	r.Header.Set("X-Request-Id", "visible-id")

	got := HTTPRequestToStr(context.Background(), r)

	for _, secret := range []string{"secret", "hunter2", "tokenuser"} {
		if strings.Contains(got, secret) {
			t.Errorf("TestHTTPRequestToStr: got %s, want it to not contain %q", got, secret)
		}
	}
	for _, want := range []string{"visible-id", "/path", body, "[REDACTED]"} {
		if !strings.Contains(got, want) {
			t.Errorf("TestHTTPRequestToStr: got %s, want it to contain %q", got, want)
		}
	}
	if got := r.Header.Get("Authorization"); got != "Bearer secret-token" {
		t.Errorf("TestHTTPRequestToStr: request Authorization header changed to %q", got)
	}
	if b, err := io.ReadAll(r.Body); err != nil || string(b) != body {
		t.Errorf("TestHTTPRequestToStr: reading the body afterwards: got %q, %v, want %q", b, err, body)
	}
}

func TestHTTPRequestToStrLargeBody(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("b", 100<<10)
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))

	got := HTTPRequestToStr(context.Background(), r)
	if len(got) != maxRequestLogBytes+len(truncatedSuffix) || !strings.HasSuffix(got, truncatedSuffix) {
		t.Errorf("TestHTTPRequestToStrLargeBody: got %d bytes, want it truncated to %d bytes", len(got), maxRequestLogBytes)
	}
	if b, err := io.ReadAll(r.Body); err != nil || string(b) != body {
		t.Errorf(
			"TestHTTPRequestToStrLargeBody: reading the body afterwards: got %d bytes, %v, want %d bytes",
			len(b), err, len(body),
		)
	}
}

func TestHTTPRequestToStrNilURL(t *testing.T) {
	t.Parallel()

	got := HTTPRequestToStr(context.Background(), &http.Request{Method: http.MethodGet})
	if !strings.Contains(got, `"method":"GET"`) {
		t.Errorf("TestHTTPRequestToStrNilURL: got %s, want the request converted", got)
	}
}

// errAfterReader returns data, then err once, then EOF.
type errAfterReader struct {
	data string
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if r.data == "" {
		err := r.err
		r.err = io.EOF
		return 0, err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// TestHTTPRequestToStrBodyReadError checks that a body read error neither stops the request from being logged nor
// loses the bytes already read from the body.
func TestHTTPRequestToStrBodyReadError(t *testing.T) {
	t.Parallel()

	const partial = "partial body"
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Body = io.NopCloser(&errAfterReader{data: partial, err: io.ErrUnexpectedEOF})

	got := HTTPRequestToStr(context.Background(), r)
	for _, want := range []string{`"method":"POST"`, partial, "body read error: " + io.ErrUnexpectedEOF.Error()} {
		if !strings.Contains(got, want) {
			t.Errorf("TestHTTPRequestToStrBodyReadError: got %s, want it to contain %q", got, want)
		}
	}
	if b, err := io.ReadAll(r.Body); string(b) != partial || err != io.ErrUnexpectedEOF {
		t.Errorf(
			"TestHTTPRequestToStrBodyReadError: reading the body afterwards: got %q, %v, want %q, %v",
			b, err, partial, io.ErrUnexpectedEOF,
		)
	}
	if b, err := io.ReadAll(r.Body); len(b) != 0 || err != nil {
		t.Errorf("reading after the one-shot error: got %q, %v, want EOF", b, err)
	}
}

func TestObjectToStrTruncatesAtRuneBoundary(t *testing.T) {
	// The opening JSON quote leaves only two bytes of the three-byte rune below the cutoff.
	prefix := strings.Repeat("x", maxRequestLogBytes-3)
	got := ObjectToStr(t.Context(), prefix+"\u20ac")
	if !utf8.ValidString(got) || got != `"`+prefix+truncatedSuffix {
		t.Errorf("truncated string did not end at the last complete rune")
	}
}

// TestRequestToStrInvalidUTF8 checks that invalid UTF-8 in a request does not stop it from being logged.
func TestRequestToStrInvalidUTF8(t *testing.T) {
	t.Parallel()

	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body-\xff"))
	r.Header.Set("X-Invalid", "header-\xff")
	got := HTTPRequestToStr(context.Background(), r)
	for _, want := range []string{`"method":"POST"`, "header-\ufffd", "body-\ufffd"} {
		if !strings.Contains(got, want) {
			t.Errorf("TestRequestToStrInvalidUTF8(HTTPRequestToStr): got %s, want it to contain %q", got, want)
		}
	}

	got = ObjectToStr(context.Background(), map[string]string{"k": "object-\xff"})
	if !strings.Contains(got, "object-\ufffd") {
		t.Errorf("TestRequestToStrInvalidUTF8(ObjectToStr): got %s, want it to contain %q", got, "object-\ufffd")
	}
}

// secretType returns a message type, registered in protoregistry.GlobalTypes, that has a debug_redact field:
//
//	message Secret {
//	  string user = 1;
//	  string password = 2 [debug_redact = true];
//	  Secret child = 3;
//	  repeated Secret list = 4;
//	  map<string, Secret> map = 5;
//	  google.protobuf.Any any = 6;
//	}
var secretType = sync.OnceValues(func() (protoreflect.MessageType, error) {
	type fieldType = descriptorpb.FieldDescriptorProto_Type
	field := func(name string, num int32, typ fieldType, typeName string) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{
			Name:   proto.String(name),
			Number: proto.Int32(num),
			Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			Type:   typ.Enum(),
		}
		if typeName != "" {
			f.TypeName = proto.String(typeName)
		}
		return f
	}
	str, msg := descriptorpb.FieldDescriptorProto_TYPE_STRING, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE

	password := field("password", 2, str, "")
	password.Options = &descriptorpb.FieldOptions{DebugRedact: proto.Bool(true)}
	list := field("list", 4, msg, ".errors.test.Secret")
	list.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	mapField := field("map", 5, msg, ".errors.test.Secret.MapEntry")
	mapField.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()

	fdp := &descriptorpb.FileDescriptorProto{
		Name:       proto.String("errors/requests_test/secret.proto"),
		Package:    proto.String("errors.test"),
		Syntax:     proto.String("proto3"),
		Dependency: []string{"google/protobuf/any.proto"},
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("Secret"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("user", 1, str, ""),
					password,
					field("child", 3, msg, ".errors.test.Secret"),
					list,
					mapField,
					field("any", 6, msg, ".google.protobuf.Any"),
				},
				NestedType: []*descriptorpb.DescriptorProto{
					{
						Name: proto.String("MapEntry"),
						Field: []*descriptorpb.FieldDescriptorProto{
							field("key", 1, str, ""),
							field("value", 2, msg, ".errors.test.Secret"),
						},
						Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
					},
				},
			},
		},
	}
	fd, err := protodesc.NewFile(fdp, protoregistry.GlobalFiles)
	if err != nil {
		return nil, err
	}
	mt := dynamicpb.NewMessageType(fd.Messages().ByName("Secret"))
	if err := protoregistry.GlobalTypes.RegisterMessage(mt); err != nil {
		return nil, err
	}
	return mt, nil
})

func TestProtoRequestToStrRedacts(t *testing.T) {
	t.Parallel()

	mt, err := secretType()
	if err != nil {
		t.Fatal(err)
	}
	fields := mt.Descriptor().Fields()
	newSecret := func(user string) protoreflect.Message {
		m := mt.New()
		m.Set(fields.ByName("user"), protoreflect.ValueOfString(user))
		m.Set(fields.ByName("password"), protoreflect.ValueOfString("pw-"+user))
		return m
	}

	anyInner := newSecret("anyuser")
	anyInner.Set(fields.ByName("child"), protoreflect.ValueOfMessage(newSecret("anychild")))
	anyVal, err := anypb.New(anyInner.Interface())
	if err != nil {
		t.Fatal(err)
	}

	top := newSecret("top")
	top.Set(fields.ByName("child"), protoreflect.ValueOfMessage(newSecret("child")))
	list := top.Mutable(fields.ByName("list")).List()
	list.Append(protoreflect.ValueOfMessage(newSecret("listuser")))
	m := top.Mutable(fields.ByName("map")).Map()
	m.Set(protoreflect.ValueOfString("k").MapKey(), protoreflect.ValueOfMessage(newSecret("mapuser")))
	top.Set(fields.ByName("any"), protoreflect.ValueOfMessage(anyVal.ProtoReflect()))
	orig := proto.Clone(top.Interface())

	got := ProtoRequestToStr(context.Background(), top.Interface())

	if strings.Contains(got, "pw-") || strings.Contains(got, "password") {
		t.Errorf("TestProtoRequestToStrRedacts: got %s, want all password fields omitted", got)
	}
	for _, want := range []string{"top", "child", "listuser", "mapuser", "anyuser", "anychild"} {
		if !strings.Contains(got, `"`+want+`"`) {
			t.Errorf("TestProtoRequestToStrRedacts: got %s, want it to contain %q", got, want)
		}
	}
	if !proto.Equal(top.Interface(), orig) {
		t.Errorf("TestProtoRequestToStrRedacts: the request was modified")
	}
}

func TestProtoRequestToStrUnresolvableAny(t *testing.T) {
	t.Parallel()

	a := &anypb.Any{TypeUrl: "type.googleapis.com/errors.test.NotRegistered", Value: []byte("\x0a\x06pw-any")}
	got := ProtoRequestToStr(context.Background(), a)
	if strings.Contains(got, "pw-any") {
		t.Errorf("TestProtoRequestToStrUnresolvableAny: got %s, want the value not logged", got)
	}
}

func TestProtoRequestToStrSize(t *testing.T) {
	t.Parallel()

	got := ProtoRequestToStr(context.Background(), wrapperspb.String(strings.Repeat("a", 70<<10)))
	if strings.Contains(got, "aaaa") || !strings.Contains(got, "exceeds log limit") {
		t.Errorf("TestProtoRequestToStrSize(large request): got %d bytes, want the request not converted", len(got))
	}

	// Under the size limit, but JSON escapes each control character as 6 bytes.
	got = ProtoRequestToStr(context.Background(), wrapperspb.String(strings.Repeat("\x01", 20<<10)))
	if len(got) != maxRequestLogBytes+len(truncatedSuffix) || !strings.HasSuffix(got, truncatedSuffix) {
		t.Errorf(
			"TestProtoRequestToStrSize(large JSON): got %d bytes, want it truncated to %d bytes",
			len(got), maxRequestLogBytes,
		)
	}
}

func TestObjectToStrSize(t *testing.T) {
	t.Parallel()

	got := ObjectToStr(context.Background(), map[string]string{"k": strings.Repeat("a", 100<<10)})
	if len(got) != maxRequestLogBytes+len(truncatedSuffix) || !strings.HasSuffix(got, truncatedSuffix) {
		t.Errorf("TestObjectToStrSize: got %d bytes, want it truncated to %d bytes", len(got), maxRequestLogBytes)
	}
}
