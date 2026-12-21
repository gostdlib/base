package errors

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"unicode/utf8"

	"github.com/go-json-experiment/json"
	"github.com/go-json-experiment/json/jsontext"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// maxRequestLogBytes caps how much of a request is converted for logging. Requests are logged on
// every failed RPC, so this bounds memory and log volume for large or attacker-supplied requests.
const maxRequestLogBytes = 64 << 10

// redactedHeaders are HTTP headers whose values are never logged.
var redactedHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie", "X-Api-Key"}

// RequestConversion is a function type that defines how to convert a request object of type T into a string representation.
// This is intended to be used for logging purposes. If the conversion fails, it should return a string that indicates the
// failure, rather than an error, as this will be attached to log attributes.
type RequestConversion func(ctx context.Context, v any) string

// RequestSwitchCase is a struct that holds a reflect.Type and a corresponding RequestConversion function.
// This allows you to define different conversion strategies for different types of request objects, and switch between them at
// runtime based on the type of the request.
type RequestSwitchCase struct {
	Type       reflect.Type
	Conversion RequestConversion
}

// RequestToStr provides a methodology for converting a request object to a string. This allows you to apply it
// as an attribute value for use in logging.
type RequestToStr struct {
	Switch  []RequestSwitchCase
	Default RequestConversion
}

// Convert takes a request object and attempts to convert it to a string using the defined RequestSwitches.
// If no matching type is found, it uses the Default conversion function if provided, or returns a message
// indicating that no conversion was found.
func (r *RequestToStr) Convert(ctx context.Context, req any) string {
	rt := reflect.TypeOf(req)
	for _, s := range r.Switch {
		if rt == s.Type || (s.Type.Kind() == reflect.Interface && rt != nil && rt.Implements(s.Type)) {
			return s.Conversion(ctx, req)
		}
	}
	if r.Default == nil {
		return fmt.Sprintf("no conversion found for request of type %T", req)
	}
	return r.Default(ctx, req)
}

// ProtoRequestToStr is a RequestConversion function that converts a proto.Message into its JSON string representation.
// Fields marked with the debug_redact field option are omitted, including in messages held in a google.protobuf.Any.
// Messages larger than 64 KiB are not converted and the output is truncated to 64 KiB.
func ProtoRequestToStr(ctx context.Context, v any) string {
	var err error
	msg, ok := v.(proto.Message)
	if !ok {
		return fmt.Sprintf("ProtoRequestToStr received a non-proto.Message type: %T", v)
	}
	if size := proto.Size(msg); size > maxRequestLogBytes {
		return fmt.Sprintf("request %T of %d bytes exceeds log limit of %d bytes", v, size, maxRequestLogBytes)
	}

	msg = proto.Clone(msg)
	redactProto(msg.ProtoReflect())

	reqBytes, err := protojson.Marshal(msg)
	if err != nil {
		reqBytes = fmt.Appendf(nil, "unable to marshal proto.Message due to error: %s", err)
	}
	return truncateLog(reqBytes)
}

// redactProto clears all fields in m (recursively) that have the debug_redact field option set.
func redactProto(m protoreflect.Message) {
	if m.Descriptor().FullName() == anyFullName {
		redactAny(m)
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if opts, ok := fd.Options().(*descriptorpb.FieldOptions); ok && opts.GetDebugRedact() {
			m.Clear(fd)
			return true
		}
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
					redactProto(mv.Message())
					return true
				})
			}
		case fd.IsList():
			if fd.Message() != nil {
				l := v.List()
				for i := 0; i < l.Len(); i++ {
					redactProto(l.Get(i).Message())
				}
			}
		case fd.Message() != nil:
			redactProto(v.Message())
		}
		return true
	})
}

const anyFullName protoreflect.FullName = "google.protobuf.Any"

// redactAny redacts the message held in the google.protobuf.Any m. protojson expands an Any whose type is in
// protoregistry.GlobalTypes, so its value must be redacted too. If the type is not registered, protojson fails to
// marshal the request, so the value is never logged. If the value cannot be redacted, it is cleared.
func redactAny(m protoreflect.Message) {
	fields := m.Descriptor().Fields()
	urlFD, valueFD := fields.ByName("type_url"), fields.ByName("value")
	if urlFD == nil || valueFD == nil {
		return
	}
	mt, err := protoregistry.GlobalTypes.FindMessageByURL(m.Get(urlFD).String())
	if err != nil {
		return
	}
	inner := mt.New()
	if err := proto.Unmarshal(m.Get(valueFD).Bytes(), inner.Interface()); err != nil {
		m.Clear(valueFD)
		return
	}
	redactProto(inner)
	b, err := proto.Marshal(inner.Interface())
	if err != nil {
		m.Clear(valueFD)
		return
	}
	m.Set(valueFD, protoreflect.ValueOfBytes(b))
}

func truncateLog(b []byte) string {
	if len(b) > maxRequestLogBytes {
		end := maxRequestLogBytes
		for end > 0 && !utf8.RuneStart(b[end]) {
			end--
		}
		b = append(b[:end:end], "...[truncated]"...)
	}
	return bytesToStr(b)
}

// HTTPRequestToStr is a RequestConversion function that converts v into its JSON string representation. v must be *http.Request.
// The values of credential headers (Authorization, Proxy-Authorization, Cookie, Set-Cookie, X-Api-Key), the URL query
// and the URL userinfo are redacted. At most 64 KiB of the body is read, and the body can still be read in full afterwards.
// If reading the body fails, the bytes read so far and the error are logged, and they are still returned by the body.
// Invalid UTF-8 is replaced with U+FFFD. The output is truncated to 64 KiB.
func HTTPRequestToStr(ctx context.Context, v any) string {
	var err error
	msg, ok := v.(*http.Request)
	if !ok {
		return fmt.Sprintf("HTTPRequestToStr received a non-*http.Request type: %T", v)
	}
	reqBytes, err := requestToJSON(msg)
	if err != nil {
		reqBytes = fmt.Appendf(nil, "unable to marshal *http.Request due to error: %s", err)
	}
	return truncateLog(reqBytes)
}

// ObjectToStr is a RequestConversion function that attempts to convert any object into a string representation.
// It attempts a JSON conversion. Invalid UTF-8 is replaced with U+FFFD, so a request cannot avoid being logged by
// containing it. The output is truncated to 64 KiB.
func ObjectToStr(ctx context.Context, v any) string {
	reqBytes, err := json.Marshal(v, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		reqBytes = fmt.Appendf(nil, "unable to marshal request %T object due to error: %s", v, err.Error())
	}
	return truncateLog(reqBytes)
}

// JSONRequest is a simplified version of http.Request for JSON serialization
type JSONRequest struct {
	Method        string              `json:"method"`
	URL           string              `json:"url"`
	Header        map[string][]string `json:"header"`
	ContentLength int64               `json:"content_length"`
	Host          string              `json:"host"`
	RemoteAddr    string              `json:"remote_addr"`
	RequestURI    string              `json:"request_uri"`
	Body          string              `json:"body"`
}

// replayBody returns the bytes and any error consumed by logging before resuming the original body.
type replayBody struct {
	io.ReadCloser
	prefix  *bytes.Reader
	readErr error
}

func (b *replayBody) Read(p []byte) (int, error) {
	if b.prefix != nil {
		if b.prefix.Len() > 0 {
			return b.prefix.Read(p)
		}
		b.prefix = nil
	}
	if err := b.readErr; err != nil {
		b.readErr = nil
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

func requestToJSON(r *http.Request) ([]byte, error) {
	var bodyBytes []byte
	var readErr error
	// Read at most maxRequestLogBytes of the body and put what was read back in front of the
	// remainder so the body can still be read in full.
	if r.Body != nil && r.Body != http.NoBody {
		orig := r.Body
		bodyBytes, readErr = io.ReadAll(io.LimitReader(orig, maxRequestLogBytes))
		r.Body = &replayBody{ReadCloser: orig, prefix: bytes.NewReader(bodyBytes), readErr: readErr}
	}

	header := r.Header.Clone()
	for k := range header {
		// Keys are not always canonical, for example when the Header map is built directly.
		if slices.Contains(redactedHeaders, http.CanonicalHeaderKey(k)) {
			header[k] = []string{"[REDACTED]"}
		}
	}
	// Query strings and userinfo often carry credentials (tokens, SAS signatures, passwords).
	var u url.URL
	if r.URL != nil {
		u = *r.URL
	}
	if u.User != nil {
		u.User = url.User("REDACTED")
	}
	if u.RawQuery != "" {
		u.RawQuery = "[REDACTED]"
	}
	var requestURI string
	if r.RequestURI != "" {
		requestURI = u.RequestURI()
	}

	body := string(bodyBytes)
	if readErr != nil {
		body += fmt.Sprintf("...[body read error: %s]", readErr)
	}

	jr := JSONRequest{
		Method:        r.Method,
		URL:           u.String(),
		Header:        header,
		ContentLength: r.ContentLength,
		Host:          r.Host,
		RemoteAddr:    r.RemoteAddr,
		RequestURI:    requestURI,
		Body:          body,
	}
	return json.Marshal(jr, jsontext.AllowInvalidUTF8(true))
}
