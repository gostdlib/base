// Package firstinstall holds a test that must run in its own process: OpenTelemetry hands the global meter provider's
// placeholder off to the first installed provider only once per process, so the test that checks that handoff
// cannot share a test binary with any other test that installs a provider. The package has no other code.
package firstinstall
