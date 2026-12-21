// Package grpc contains a filter for use in our sampler.Filtered sampler that will match
// gRPC calls based on metadata.
package grpc

import (
	"context"
	"fmt"
	"regexp"

	grpcContext "github.com/gostdlib/base/context/grpc"
)

// Matcher is used to match a call based on attributes and is used in decision making on
// if a call should be sampled outside of the normal sampling process. A call matches if every
// non-empty field matches. Fields that are empty are not used in the matching process. A Matcher
// with no fields set matches nothing.
type Matcher struct {
	// Op is a regular expression that will be used to match the operation name.
	// An empty string will match all operations.
	Op string
	// CustomerID is a regular expression that will be used to match the customer ID.
	// An empty string will match all customers. The customer ID is supplied by the caller in
	// gRPC metadata and is not authenticated.
	CustomerID string

	op         *regexp.Regexp
	customerID *regexp.Regexp
}

// Match returns true if the filter matches the given context. This will cause the call to be
// sampled.
func (m Matcher) Match(ctx context.Context) bool {
	md := grpcContext.GetMetadata(ctx)
	if md.IsZero() {
		return false
	}

	if m.op == nil && m.customerID == nil {
		return false
	}
	if m.op != nil && !m.op.MatchString(md.Op) {
		return false
	}
	if m.customerID != nil && !m.customerID.MatchString(md.CustomerID) {
		return false
	}
	return true
}

// Compile compiles the regular expressions for the filter. This returns a new filter with the
// compiled regular expressions. This should be called before using the filter.
func (m Matcher) Compile() (Matcher, error) {
	var err error
	m.op, m.customerID = nil, nil
	if m.Op != "" {
		m.op, err = regexp.Compile(m.Op)
		if err != nil {
			return Matcher{}, fmt.Errorf("sampler Matcher had bad regular expression(%s) for Op: %w", m.Op, err)
		}
	}
	if m.CustomerID != "" {
		m.customerID, err = regexp.Compile(m.CustomerID)
		if err != nil {
			return Matcher{}, fmt.Errorf("sampler Matcher had bad regular expression(%s) for CustomerID: %w", m.CustomerID, err)
		}
	}
	return m, nil
}

// MustCompile compiles the regular expressions for the filter. This returns a new filter with the
// compiled regular expressions. This should be called before using the filter. If there is an error
// this will panic.
func (m Matcher) MustCompile() Matcher {
	m, err := m.Compile()
	if err != nil {
		panic(err)
	}
	return m
}
