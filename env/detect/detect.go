// Package detect provides functions to detect the environment the application is running in. It is
// intended to be used either in a main function or automatically used in a program calling init.Service().
package detect

import (
	"context"
	"os"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	typedV1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// base is the base environment the application is running in. Set by Init().
var base RunEnv

var baseIs is

// Init initializes the environment detection. This should be called as early as possible in the application.
func Init() {
	if base.alreadyRun {
		return
	}
	defer func() {
		base.alreadyRun = true
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if baseIs.k8(ctx) {
		var err error
		base.IsKubernetes = true
		base.IsKind, err = baseIs.kindCluster(ctx)
		if err != nil {
			base.Err = err
			return
		}
	}
}

// Env returns the environment the application is running in.
func Env() RunEnv {
	return base
}

// RunEnv details the environment the application is running in.
// TODO: Add more fields, like if we are running in other environments, CCP, underlay, ...
type RunEnv struct {
	// IsKubernetes is true if the application is running in a Kubernetes cluster.
	IsKubernetes bool
	// IsKind is true if the application is running in a Kind cluster.
	IsKind bool

	// Err is the error that occurred during the detection of the environment.
	Err error

	// IgnoreTesting is a flag to ignore if testing.Testing() is true for the purpose
	// of .Prod() . Normally being in a test environment makes .Prod() return false. But if
	// you are doing a test with a RunEnv and want Prod() to return true, set this to true.
	// This only works in tests.
	IgnoreTesting bool

	alreadyRun bool
}

// Prod checks if the current cluster is a production cluster.
func (b RunEnv) Prod() bool {
	if testing.Testing() {
		if !b.IgnoreTesting {
			return false
		}
	}
	if b.IsKubernetes && !b.IsKind {
		return true
	}
	return false
}

// is is a helper to detect current cluster types.
type is struct {
	testKind func(ctx context.Context) (bool, error)
}

// k8 checks if the application is running in a Kubernetes cluster.
func (i is) k8(ctx context.Context) bool {
	return os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}

// kindLabel is the node label that marks a node as part of a kind cluster.
const kindLabel = "kind.x-k8s.io/cluster"

// kindCluster checks if the current cluster is a kind cluster. Every node must have kindLabel. A kubelet can
// set this label on its own Node (NodeRestriction only protects kubernetes.io and k8s.io labels), so a single
// labeled node must not move every workload in the cluster out of production mode.
func (i is) kindCluster(ctx context.Context) (bool, error) {
	if testing.Testing() && i.testKind != nil {
		return i.testKind(ctx)
	}

	lister, err := i.nodeLister(ctx)
	if err != nil {
		return false, err
	}

	return i.kindFromLister(ctx, lister)
}

// kindFromLister reports if there is at least one node and every node has kindLabel.
func (i is) kindFromLister(ctx context.Context, lister typedV1.NodeInterface) (bool, error) {
	unlabeled, err := i.anyNode(ctx, lister, "!"+kindLabel)
	if err != nil || unlabeled {
		return false, err
	}
	return i.anyNode(ctx, lister, kindLabel)
}

// anyNode reports if any node matches the label selector. It requests one node at a time. A limited list with a
// selector can return zero items while more exist, so continue tokens are followed.
func (i is) anyNode(ctx context.Context, lister typedV1.NodeInterface, selector string) (bool, error) {
	opts := metav1.ListOptions{LabelSelector: selector, Limit: 1}
	for {
		nodes, err := lister.List(ctx, opts)
		if err != nil {
			return false, err
		}
		if len(nodes.Items) > 0 {
			return true, nil
		}
		if nodes.Continue == "" {
			return false, nil
		}
		opts.Continue = nodes.Continue
	}
}

// nodeLister returns a nodeLister for the current cluster.
func (i is) nodeLister(ctx context.Context) (typedV1.NodeInterface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}

	clientSet, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}

	return clientSet.CoreV1().Nodes(), nil
}
