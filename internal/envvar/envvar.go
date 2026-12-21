// Package envvar holds the environment variables used by all base/ packages.
package envvar

const (
	// TracingEndpoint is the environment variable that contains the OTLP endpoint to use
	// for open telemetry tracing. If set, base/ will attempt to setup tracing to this endpoint.
	TracingEndpoint = "TracingEndpoint"
	// TracingTLS, if set to a true value (see strconv.ParseBool), makes the trace exporter connect to
	// TracingEndpoint using TLS with the system root CAs instead of an insecure connection.
	TracingTLS = "TracingTLS"
)
