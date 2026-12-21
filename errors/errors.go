/*
Package errors provides an error type suitable for all errors returned by packages used to build services using
the base/ set of packages. This error type can be used to automatically handle error logging and RPC error returns.

This package should be used to build a service specific error package and not used directly.

Services should create their own errors packages. For new projects this is done with the genproject
tool, which scaffolds the package for you. For an existing project, copy genproject/tmpls/errors.tmpl
(it is a complete Go file) and fill in your own categories and types. Remember that you must run
"go generate" for everything to work. The template includes wrappers for the stdlib errors functions,
which prevents needing to import multiple "errors" packages with renaming.

This package is meant to allow extended errors that add additional attributes to our "Error" type.
For example, you could create a SQLQueryErr like so:

		// SQLQueryErr is an example of a custom error that can be used to wrap a SQL error for more information.
		// Should be created with NewSQLQueryErr().
		type SQLQueryErr struct {
			// Query is the SQL query that was being executed.
			Query string
			// Msg is the error message from the SQL query.
			Msg   error
		}

		// NewSQLQueryErr creates a new SQLQueryErr wrapped in Error.
		func NewSQLQueryErr(q string, msg error) Error {
			return E(
				CatInternal,
				TypeUnknown,
				SQLQueryErr{
					Query: q,
					Msg:   msg,
				},
	   			WithCallNum(2),
			)
		}

		// Error returns the error message.
		func (s SQLQueryErr) Error() string {
			return s.Msg.Error()
		}

		// Is returns true if the target is an SQLQueryErr type regardless of the Query or Msg.
		func (s SQLQueryErr) Is(target error) bool {
			if _, ok := target.(SQLQueryErr); ok {
				return true
			}
			return false
		}

		// Unwrap unwraps the error.
		func (s SQLQueryErr) Unwrap() error {
			return s.Msg
		}

		// Attrs implements the Attrer.Attrs() interface.
		func (s SQLQueryErr) Attrs() []slog.Attr {
			// You will notice here that I group the attributes with a category that includes the package path.
			// This is to prevent attribute name collisions with other packages.
			return []slog.Attr{slog.Group("package/path.SQLQueryErr", "Query", s.Query)}
		}

Now a program can create a compatible error that will detail our additional attributes for logging.

	// Example of creating a SQLQueryErr
	err := errors.NewSQLQueryErr("SELECT * FROM users", errors.New("SQL Error"))

In the case you want to have a more detailed top level error message than Error provides, it is simple to provide this
extra data in the error message.  Simply replace the `E` constructor in your `errors` package with custom one:

	// Args are arguments for creating our Error type.
	type Args struct {
		Category Category
		Type type
		Msg error

		ExtraField string
	}

	// Extended is an example of an the extended Error type containing the extra field.
	// This extra field will ge promoted to the top level of the log message.
	type Extended struct {
		ExtraField string
	}

	// Error returns the error message.
	func (s Extended) Error() string {
		return s.Msg.Error()
	}

	// Unwrap unwraps the error.
	func (s Extended) Unwrap() error {
		return s.Msg
	}

	// Attrs implements the Attrer.Attrs() interface.
	func (s Extended) Attrs() []slog.Attr {
		// Notice that unlike in the SQLQueryErr, we are not grouping the attributes.
		// This will cause the attributes to be at the top level of the log message.
		// This is generally only done in places like this where we are extending the base error.
		return []slog.Attr{
			slog.Any("ExtraField", s.ExtraField),
		}
	}

	// E creates a new Error with the given parameters.
	func E(ctx context.Context, args Args) E {
		return errors.E(ctx, s.Category, s.Type, Extended{ExtraField: s.ExtraField, Msg: s.Msg})
	}

Our E constructor now returns an Extended type that includes the exta field we wanted and can be used to
wrap other errors. This pattern can easily be extended to include more fields as needed if all errors require
these additional fields.

Note: This package returns concrete types.  While our constructors return our concrete type, functions or methods
returning the value should always return the error interface and never our custom "Error" concrete type.

There is a sub-directory called example/ that shows an errors package for a service which can be the
base for your package.
*/
package errors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
	"unsafe"

	"github.com/gostdlib/base/concurrency/sync"
	goctx "github.com/gostdlib/base/context"
	ictx "github.com/gostdlib/base/internal/context"
	ierr "github.com/gostdlib/base/internal/errors"
	"github.com/gostdlib/base/retry/exponential"
	"github.com/gostdlib/base/telemetry/log"
	"github.com/gostdlib/base/telemetry/otel/trace/span"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"

	otelTrace "go.opentelemetry.io/otel/trace"
)

// LogAttrer is an interface that can be implemented by an error to return a list of attributes
// used in logging.
type LogAttrer interface {
	// LogAttrs returns a []slog.Attr that will be used in logging.
	LogAttrs(ctx context.Context) []slog.Attr
}

// TraceAttrer is an interface that can be implemented by an error to return a list of attributes
// used in tracing. Keys should be prepended by the given string. This is used by Error to
// add the package name of the error type attribute key to prevent collisions.
type TraceAttrer interface {
	TraceAttrs(ctx context.Context, prepend string, attrs span.Attributes) span.Attributes
}

// Category is the category of the error.
type Category interface {
	Category() string
}

// Type is the type of the error.
type Type interface {
	Type() string
}

type errImplements interface {
	error
	LogAttrer

	Is(target error) bool
	Unwrap() error
}

// Validate we implement the correct interfaces.
var _ errImplements = Error{}

// Error is the basic error type that is used to represent an error. Users should create their own
// "errors" package for their service with an E() method that creates a type that returns Error
// with their information. Any type that implements Error should also
// be JSON serializable for logging output.
// Error represents an error that has a category and a type. Created with E(), should not be hand created.
type Error struct {
	// Category is the category of the error. Should always be provided.
	Category Category
	// Type is the type of the error. This is a subcategory of the Category.
	// It is not always provided.
	Type Type
	// Msg is the message of the error.
	Msg error
	// MsgOveride is the message that should be used in place of the error message. This can happen
	// if the error message is sensitive or contains PII. It is used by Error(), Log() and tracing.
	// Use WithMsgOverride() so that it is applied before the error is recorded on the trace span;
	// setting this field after E() returns does not change what was already recorded on the span.
	MsgOverride string

	// File is the file that the error was created in. This is automatically
	// filled in by the E().
	File string
	// Line is the line that the error was created on. This is automatically
	// filled in by the E().
	Line int
	// ErrTime is the time that the error was created. This is automatically filled
	// in by E(). This is in UTC.
	ErrTime time.Time
	// StackTrace is the stack trace of the error. This is automatically filled
	// in by E() if WithStackTrace() is used.
	StackTrace string
	// LogLevel is the log level that should be used when logging this error. By default this is
	// slog.LevelError, but in some cases you may want to log at a different level, such as slog.LevelWarn for a retryable error.
	LogLevel slog.Level
	// IsFunc is a function that can be used to override the Is() method. This is useful for
	// cases where you want to consider two errors the same even if they have different categories or types,
	// such as in the case of a SQLQueryErr where you want to consider all SQLQueryErrs the same regardless of the
	// query or error message.
	IsFunc func(target error) bool

	attrs []slog.Attr
}

// ErrPermanent indicates an error is permanent and cannot be retried. It should not be used directly,
// but wrapped in another error (fmt.Errorf("%w: %w", err, ErrPermanent)). You can determine if an error
// is permanent with Is(err, ErrPermanent). This is the same sentinel used by the retry/exponential
// package, which stops retrying when it sees a permanent error.
var ErrPermanent = exponential.ErrPermanent

// EOption is an optional argument for E().
type EOption = ierr.EOption

// WithSuppressTraceErr will prevent the trace as being recorded with an error status.
// The trace will still receive the error message. This is useful for errors that are
// retried and you only want to get a status of error if the error is not resolved.
func WithSuppressTraceErr() EOption {
	return func(e ierr.EOpts) ierr.EOpts {
		e.SuppressTraceErr = true
		return e
	}
}

// WithCallNum is used if you need to set the runtime.CallNum() in order to get the correct filename and line.
// This can happen if you create a call wrapper around E(), because you would then need to look up one more stack frame
// for every wrapper. This defaults to 1 which sets to the frame of the caller of E().
func WithCallNum(i int) EOption {
	return func(e ierr.EOpts) ierr.EOpts {
		e.CallNum = i
		return e
	}
}

// WithStackTrace will add a stack trace to the error. This is useful for debugging in certain rare
// cases. This is not recommended for general use as it can cause performance issues when errors
// are created frequently.
func WithStackTrace() EOption {
	return func(e ierr.EOpts) ierr.EOpts {
		e.StackTrace = true
		return e
	}
}

// WithAttrs adds the given attributes to the error. These attributes will be included
// in logging output. This is in addition to any attributes that are in the Context.
func WithAttrs(attrs ...slog.Attr) EOption {
	return func(e ierr.EOpts) ierr.EOpts {
		e.Attrs = append(e.Attrs, attrs...)
		return e
	}
}

// WithLogLevel sets the log level that should be used when logging this error. By default this is slog.LevelError,
// but in some cases you may want to log at a different level, such as slog.LevelWarn for a retryable error.
// Note that this does not affect the trace status, which will still be recorded as an error unless
// WithSuppressTraceErr() is used.
func WithLogLevel(level slog.Level) EOption {
	return func(e ierr.EOpts) ierr.EOpts {
		e.LogLevel = level
		return e
	}
}

// WithMsgOverride sets Error.MsgOverride. Use this instead of setting the field after E() returns
// so that the original (possibly sensitive) message is not recorded on the trace span.
// If the message passed to E() is already an Error, the override is applied to the returned Error, but that
// Error was recorded on its trace span when it was created, so use WithMsgOverride() when creating it.
func WithMsgOverride(msg string) EOption {
	return func(e ierr.EOpts) ierr.EOpts {
		e.MsgOverride = msg
		return e
	}
}

var now = time.Now

// E creates a new Error with the given parameters. If the message is already an Error, it will be returned instead,
// with only WithMsgOverride() applied to it.
// A new Error increments the errors_created counter (meter "github.com/gostdlib/base/errors") with the attributes
// error.category and error.type, using the MeterProvider attached to ctx or else metrics.Default().
func E(ctx context.Context, c Category, t Type, msg error, options ...EOption) Error {
	opts := ierr.EOpts{CallNum: 1, LogLevel: slog.LevelError}

	// Apply local options.
	for _, o := range options {
		opts = o(opts)
	}

	// Apply call specific options.
	for _, o := range ictx.EOptions(ctx) {
		opts = o(opts)
	}

	if e, ok := msg.(Error); ok {
		// Dropping a requested override here would expose the message the caller asked to hide.
		if opts.MsgOverride != "" {
			e.MsgOverride = opts.MsgOverride
		}
		return e
	}

	_, filename, line, ok := runtime.Caller(opts.CallNum)
	if !ok {
		filename = "unknown"
	}

	if msg == nil {
		msg = errors.New("bug: nil error")
	}

	var st string
	if opts.StackTrace {
		st = bytesToStr(debug.Stack())
	}

	attrs := make([]slog.Attr, 0, len(opts.Attrs)+len(goctx.Attrs(ctx)))
	attrs = append(attrs, opts.Attrs...)
	attrs = append(attrs, goctx.Attrs(ctx)...)

	e := Error{
		Category:   c,
		Type:       t,
		File:       filename,
		Line:       line,
		Msg:        msg,
		ErrTime:    now().UTC(),
		StackTrace: st,
		LogLevel:   opts.LogLevel,
		attrs:      attrs,
	}
	e.MsgOverride = opts.MsgOverride

	e.trace(ctx, opts.SuppressTraceErr)
	e.metrics(ctx)
	return e
}

// Error implements the error interface.
func (e Error) Error() string {
	if e.MsgOverride != "" {
		return e.MsgOverride
	}
	return e.Msg.Error()
}

// Is implements the errors.Is() interface. An Error is equal to another Error if the category and type are the same.
// If the target error has a nil category and type, then it will not be considered equal to any Error.
// This is to prevent accidentally considering an error with a nil category and type as equal to all errors.
// If IsFunc is provided, it will be used instead of the default behavior.
func (e Error) Is(target error) bool {
	if target == nil {
		return false
	}
	if e.IsFunc != nil {
		return e.IsFunc(target)
	}
	if targetE, ok := target.(Error); ok {
		if e.IsZero() && targetE.IsZero() {
			return true
		}
		if targetE.Category == nil && targetE.Type == nil {
			return false
		}
		return e.Category == targetE.Category && e.Type == targetE.Type
	}
	return false
}

// Unwrap unwraps the error.
func (e Error) Unwrap() error {
	return e.Msg
}

// LogAttrs implements the LogAttrer.LogAttrs() interface. Note that LogAttrs() will not get
// attrs that are in the passed Context, it returns the errors standard attributes + attributes
// from when the error was created.
func (e Error) LogAttrs(ctx context.Context) []slog.Attr {
	var (
		cat = "Unknown"
		typ = "Unknown"
	)
	if e.Category != nil {
		cat = e.Category.Category()
	}
	if e.Type != nil {
		typ = e.Type.Type()
	}

	traceID := ""
	span := span.Get(ctx)
	if span.IsRecording() {
		if span.Span.SpanContext().HasTraceID() {
			traceID = span.Span.SpanContext().TraceID().String()
		}
	}

	attrs := make([]slog.Attr, 0, 7+len(e.attrs))
	attrs = append(attrs, e.attrs...)
	if cat != "" {
		attrs = append(attrs, slog.String("Category", cat))
	}
	if typ != "" {
		attrs = append(attrs, slog.String("Type", typ))
	}
	attrs = append(
		attrs,
		slog.String("ErrSrc", e.File),
		slog.Int("ErrLine", e.Line),
		slog.Time("ErrTime", e.ErrTime.UTC()),
	)

	if traceID != "" {
		attrs = append(attrs, slog.String("TraceID", traceID))
	}

	if e.StackTrace != "" {
		attrs = append(attrs, slog.String("StackTrace", e.StackTrace))
	}

	return attrs
}

// TraceAttrs converts the error to a list of trace attributes consumable
// by the OpenTelemetry trace package. This does not include attributes on the .Msg field.
// However, it will look at the slog.Attr fields on the error and in the Context and convert
// them to trace attributes. Specifically, we support the following slog.Value kinds:
// - Bool
// - Int64
// - Uint64
// - Float64
// - String
// - Duration - adds _ns to the key and records as int64 nanoseconds
// - Time     - adds _unix_ns to the key and records as int64 unix nanoseconds
// - Group    - Supports a group of any of the above types, the key for the group becomes a namespace prefix
//
// Not supported:
// - Any       - I'm not sure what to do with this
// - LogValuer - and not sure with this either
// These are added to the attrs passed in and returned.
//
// Prepend is a string that is prepended to all attribute keys. This is should be a namespace, which should
// use the namespace method with "." in the prepend.
func (e Error) TraceAttrs(ctx context.Context, prepend string, attrs span.Attributes) span.Attributes {
	if attrs.Err() != nil {
		return attrs
	}

	if attrs.Attrs == nil {
		attrs.Attrs = make([]attribute.KeyValue, 0, 4)
	}

	// Unlike logging, we don't add time, as that gets recorded on the span.
	// No need for TraceID as it's already on the span.
	if e.Category != nil && e.Category.Category() != "" {
		attrs.Add(attribute.String("Category", e.Category.Category()))
	}
	if e.Type != nil && e.Type.Type() != "" {
		attrs.Add(attribute.String("Type", e.Type.Type()))
	}
	attrs.Add(attribute.String("ErrSrc", e.File))
	attrs.Add(attribute.Int("ErrLine", e.Line))
	for _, akv := range slogAttrsToOtelAttrs([]string{prepend}, e.attrs) {
		attrs.Add(akv)
	}

	return attrs
}

// IsZero returns true if the error is a zero value. This can be used to check if an error has been set or not.
func (e Error) IsZero() bool {
	return e.Category == nil && e.Type == nil && e.Msg == nil && e.File == "" && e.Line == 0 && e.ErrTime.IsZero() && e.StackTrace == "" && len(e.attrs) == 0 && e.LogLevel == slog.Level(0) && e.IsFunc == nil
}

// slogAttrsToOtelAttrs converts a list of slog.Attr to a list of OpenTelemetry attribute.KeyValue.
func slogAttrsToOtelAttrs(namespace []string, attrs []slog.Attr) []attribute.KeyValue {
	akvs := make([]attribute.KeyValue, 0, len(attrs))
	for _, skv := range attrs {
		akvs = append(akvs, slogAttrToOtelAttr(namespace, skv)...)
	}
	return akvs
}

// slogAttrToOtelAttr converts a single slog.Attr to a list of OpenTelemetry attribute.KeyValue.
func slogAttrToOtelAttr(namespace []string, kv slog.Attr) []attribute.KeyValue {
	namespace = append(namespace, kv.Key)
	key := strings.Join(namespace, ".")

	switch kv.Value.Kind() {
	case slog.KindBool:
		return []attribute.KeyValue{attribute.Bool(key, kv.Value.Bool())}
	case slog.KindInt64:
		return []attribute.KeyValue{attribute.Int64(key, kv.Value.Int64())}
	case slog.KindUint64:
		if kv.Value.Uint64() < math.MaxInt64 {
			return []attribute.KeyValue{attribute.Int64(key, int64(kv.Value.Uint64()))}
		}
		log.Default().Warn(fmt.Sprintf("slogAttrToOtelAttr: uint64 value %d for key %q exceeds int64 range, attribute dropped", kv.Value.Uint64(), key))
	case slog.KindFloat64:
		return []attribute.KeyValue{attribute.Float64(key, kv.Value.Float64())}
	case slog.KindString:
		return []attribute.KeyValue{attribute.String(key, kv.Value.String())}
	case slog.KindDuration:
		k := key
		if !strings.HasSuffix(k, "ns") {
			k = k + "_ns"
		}
		return []attribute.KeyValue{
			{
				Key:   attribute.Key(k),
				Value: attribute.Int64Value(int64(kv.Value.Duration())),
			},
		}
	case slog.KindTime:
		k := key
		if !strings.HasSuffix(k, "unix_ns") {
			k = k + "_unix_ns"
		}
		return []attribute.KeyValue{
			{
				Key:   attribute.Key(k),
				Value: attribute.Int64Value(int64(kv.Value.Time().UnixNano())),
			},
		}
	case slog.KindGroup:
		return slogAttrsToOtelAttrs(namespace, kv.Value.Group())
	case slog.KindAny, slog.KindLogValuer:
		log.Default().Warn(fmt.Sprintf("slogAttrToOtelAttr: unsupported slog.Value kind %v for key %q, attribute dropped", kv.Value.Kind(), key))
		return nil
	}
	return nil
}

// trace adds the error to the trace span. This is automatically done when the error is created.
func (e Error) trace(ctx context.Context, suppressTraceErr bool) {
	if ctx == nil {
		return
	}

	s := span.Get(ctx)

	if !s.IsRecording() {
		return
	}

	attrs := e.TraceAttrs(ctx, "", span.Attributes{})
	for err := errors.Unwrap(e.Msg); err != nil; err = errors.Unwrap(err) {
		if t, ok := err.(TraceAttrer); ok {
			ty := reflect.TypeOf(t)
			t.TraceAttrs(ctx, ty.PkgPath()+".", attrs)
		}
	}

	options := []otelTrace.EventOption{}
	if len(attrs.Attrs) > 0 {
		options = append(options, otelTrace.WithAttributes(attrs.Attrs...))
		options = append(options, otelTrace.WithTimestamp(e.ErrTime))
	}
	s.Span.RecordError(
		e,
		options...,
	)
	if !suppressTraceErr {
		s.Status(codes.Error, e.Error())
	}
}

const meterName = "github.com/gostdlib/base/errors"

// counterName is the name of the counter that E() increments, with the error's category and type as attributes.
const counterName = "errors_created"

// Attribute keys on the errors_created counter.
const (
	categoryKey = attribute.Key("error.category")
	typeKey     = attribute.Key("error.type")
)

var counterOpts = []metric.Int64CounterOption{metric.WithDescription("Errors created by errors.E(), by category and type.")}

// cachedCounter is the errors_created counter created from mp.
type cachedCounter struct {
	mp metric.MeterProvider
	c  metric.Int64Counter
}

// lastCounter caches the counter of the last pointer-typed MeterProvider counter() saw, so the common case of one
// provider for the life of the process does not pay for a meter and instrument lookup on every E() call.
var lastCounter sync.AtomicValue[cachedCounter]

// counter returns the errors_created counter from mp. Only a provider whose dynamic type is a pointer (as the SDK's
// is) is cached: comparing it with == cannot panic, which is not true of an arbitrary user-supplied provider. Others,
// such as the noop provider, create the counter on each call, which for them costs nothing. The false return means the
// counter could not be created; the error is not logged because E() would log it on every call.
func counter(mp metric.MeterProvider) (metric.Int64Counter, bool) {
	if mp == nil {
		return nil, false // reflect.TypeOf(nil).Kind() would panic, and E() must never panic.
	}
	ptr := reflect.TypeOf(mp).Kind() == reflect.Pointer
	if ptr {
		if cc, ok := lastCounter.LoadOk(); ok && cc.mp == mp {
			return cc.c, true
		}
	}
	c, err := mp.Meter(meterName).Int64Counter(counterName, counterOpts...)
	if err != nil {
		return nil, false
	}
	if ptr {
		lastCounter.Store(cachedCounter{mp: mp, c: c})
	}
	return c, true
}

// metrics adds one to the errors_created counter with the attributes error.category (Category.Category()) and
// error.type (Type.Type()). An error with neither a category nor a type is not counted. The MeterProvider is looked
// up on every call, from ctx or else metrics.Default(), so a provider installed later with metrics.Set() is used.
// Metrics must never make E() fail: if the counter cannot be created the error is simply not counted.
func (e Error) metrics(ctx context.Context) {
	catStr := ""
	typStr := ""
	if e.Category != nil {
		catStr = e.Category.Category()
	}
	if e.Type != nil {
		typStr = e.Type.Type()
	}

	if catStr == "" && typStr == "" {
		return // No category or type, nothing to do.
	}

	c, ok := counter(ictx.MeterProvider(ctx))
	if !ok || !c.Enabled(ctx) {
		return
	}
	c.Add(ctx, 1, metric.WithAttributes(categoryKey.String(catStr), typeKey.String(typStr)))
}

// Log logs the error with the given callID and customerID for easy lookup. Also
// logs the request that caused the error. The request is expected to be JSON serializable.
// If the req is a proto, this will used protojson to marshal it.
func (e Error) Log(ctx context.Context) {
	if e.Msg == nil {
		return
	}

	ctxAttrs := goctx.Attrs(ctx)
	logAttrs := e.LogAttrs(ctx)
	var attrs = make([]slog.Attr, 0, 3+len(logAttrs)+len(ctxAttrs))
	attrs = append(attrs, logAttrs...)
	for _, ca := range ctxAttrs {
		// E() already captured the Context attributes that existed when the error was created.
		if !containsAttr(e.attrs, ca) {
			attrs = append(attrs, ca)
		}
	}

	if f, ok := e.Msg.(LogAttrer); ok {
		attrs = append(attrs, f.LogAttrs(ctx)...)
	}

	for err := errors.Unwrap(e.Msg); err != nil; err = errors.Unwrap(err) {
		if f, ok := err.(LogAttrer); ok {
			attrs = append(attrs, f.LogAttrs(ctx)...)
		}
	}

	log.Default().LogAttrs(ctx, e.LogLevel, e.Error(), attrs...)
}

func containsAttr(attrs []slog.Attr, a slog.Attr) bool {
	for _, b := range attrs {
		if attrEqual(b, a) {
			return true
		}
	}
	return false
}

// attrEqual is slog.Attr.Equal, but compares non-comparable values (which make Equal panic) with reflect.DeepEqual.
func attrEqual(a, b slog.Attr) (eq bool) {
	defer func() {
		if recover() != nil {
			eq = a.Key == b.Key && reflect.DeepEqual(a.Value.Any(), b.Value.Any())
		}
	}()
	return a.Equal(b)
}

// bytesToStr converts a byte slice to a string without copying the data.
func bytesToStr(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}
