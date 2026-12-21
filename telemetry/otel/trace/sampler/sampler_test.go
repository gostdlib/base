package sampler

import (
	"context"
	"testing"

	internalCtx "github.com/gostdlib/base/internal/context"

	"github.com/kylelemons/godebug/pretty"
	"go.opentelemetry.io/otel/sdk/trace"
	sdkTrace "go.opentelemetry.io/otel/sdk/trace"
)

type testFilter string
type testFilterKey struct{}

func (f testFilter) Match(ctx context.Context) bool { return ctx.Value(testFilterKey{}) == f }

func TestAddFilters(t *testing.T) {
	t.Parallel()

	// We are only going to test the duplicate scenario as
	// other tests use AddFilters() for basic adding without issue.

	filters := []Filter{
		testFilter("hello"),
		testFilter("world"),
		testFilter("sunshine"),
	}

	f, err := New(sdkTrace.NeverSample())
	if err != nil {
		panic(err)
	}

	f.ReplaceFilters(filters...)

	got := *(*f.filters).Load()
	if len(got) != len(filters) {
		t.Fatalf("TestAddFilters: did not get the expected number of filters, got %d", len(got))
	}

}

func TestReplaceFilters(t *testing.T) {
	t.Parallel()

	filtersA := []Filter{
		testFilter("hello"),
		testFilter("world"),
	}
	filtersB := []Filter{
		testFilter("sunshine"),
		testFilter("hello"),
	}

	f, err := New(sdkTrace.NeverSample())
	if err != nil {
		panic(err)
	}

	f.ReplaceFilters(filtersA...)
	f.ReplaceFilters(filtersB...)

	got := *(*f.filters).Load()
	if len(got) != len(filtersB) {
		t.Fatalf("TestReplaceFilters: did not get the right number of filters")
	}
	if diff := pretty.Compare(filtersB, got); diff != "" {
		t.Errorf("TestReplaceFilters: -want/+got:\n%s", diff)
	}
}

func TestShouldSample(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		filters   []Filter
		secondary sdkTrace.Sampler
		params    trace.SamplingParameters
		want      trace.SamplingResult
	}{
		{
			name: "context.Trace() == true",
			params: trace.SamplingParameters{
				ParentContext: internalCtx.SetShouldTrace(context.Background(), true),
			},
			want: sdkTrace.SamplingResult{
				Decision: sdkTrace.RecordAndSample,
			},
		},
		{
			name: "filter match",
			filters: []Filter{
				testFilter("hello"),
			},
			params: trace.SamplingParameters{
				ParentContext: context.WithValue(context.Background(), testFilterKey{}, testFilter("hello")),
			},
			want: sdkTrace.SamplingResult{
				Decision: sdkTrace.RecordAndSample,
			},
		},
		{
			name:      "secondary match",
			secondary: sdkTrace.AlwaysSample(),
			want: sdkTrace.SamplingResult{
				Decision: sdkTrace.RecordAndSample,
			},
		},
		{
			name: "no filter no secondary",
			want: sdkTrace.SamplingResult{
				Decision: sdkTrace.Drop,
			},
		},
	}

	for _, test := range tests {
		f, err := New(test.secondary)
		if err != nil {
			panic(err)
		}
		f.ReplaceFilters(test.filters...)

		got := f.ShouldSample(test.params)
		if diff := pretty.Compare(test.want, got); diff != "" {
			t.Errorf("TestShouldSample(%s): -want/+got:\n%s", test.name, diff)
		}
	}
}

func TestShouldSampleNoFiltersSet(t *testing.T) {
	t.Parallel()

	f, err := New(sdkTrace.NeverSample())
	if err != nil {
		t.Fatal(err)
	}
	if got := f.ShouldSample(trace.SamplingParameters{ParentContext: context.Background()}); got.Decision != sdkTrace.Drop {
		t.Errorf("TestShouldSampleNoFiltersSet(New): got %v, want Drop", got.Decision)
	}

	// SetDefaultFilters() is never called in these tests.
	if got := DefaultSampler(1).ShouldSample(trace.SamplingParameters{ParentContext: context.Background()}); got.Decision != sdkTrace.RecordAndSample {
		t.Errorf("TestShouldSampleNoFiltersSet(default): got %v, want RecordAndSample", got.Decision)
	}
}
