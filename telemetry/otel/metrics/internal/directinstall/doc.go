// Package directinstall holds a test that must run in its own process: it installs the OpenTelemetry global meter
// provider with otel.SetMeterProvider directly (bypassing metrics.Set), which can happen only once per process. The
// package has no other code.
package directinstall
