package mirror

import (
	"context"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Resource is what Kubernetes calls the mirrors.
var Resource = schema.GroupVersionResource{Group: "csi.virtax.dev", Version: "v1alpha1", Resource: "mirrors"}

// Store has the mirrors. Its errors are those of Kubernetes: NotFound, AlreadyExists, and Conflict from Update when the
// mirror was changed since it was read. Everything here rests on that last one.
type Store interface {
	List(ctx context.Context) ([]*Mirror, error)
	Get(ctx context.Context, name string) (*Mirror, error)
	Create(ctx context.Context, m *Mirror) (*Mirror, error)
	Update(ctx context.Context, m *Mirror) (*Mirror, error)
	Delete(ctx context.Context, name string) error
}

// Change reads a mirror, changes it and writes it back, and starts over when somebody else was faster. It writes nothing
// when there is nothing to change.
func Change(ctx context.Context, store Store, name string, change func(m *Mirror) error) (*Mirror, error) {
	for {
		m, err := store.Get(ctx, name)
		if err != nil {
			return nil, err
		}
		before := m.Copy()
		if err := change(m); err != nil {
			return before, err
		}
		if reflect.DeepEqual(before, m) {
			return m, nil
		}
		changed, err := store.Update(ctx, m)
		if err == nil || !apierrors.IsConflict(err) || ctx.Err() != nil {
			return changed, err
		}
	}
}

// Kube is the store in Kubernetes.
type Kube struct{ Client dynamic.Interface }

func read(from *unstructured.Unstructured, err error) (*Mirror, error) {
	if err != nil {
		return nil, err
	}
	m := &Mirror{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(from.Object, m); err != nil {
		return nil, err
	}
	return m, nil
}

func written(m *Mirror) (*unstructured.Unstructured, error) {
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(m)
	if err != nil {
		return nil, err
	}
	to := &unstructured.Unstructured{Object: object}
	to.SetAPIVersion(Resource.GroupVersion().String())
	to.SetKind("Mirror")
	return to, nil
}

// List gives all mirrors.
func (k Kube) List(ctx context.Context) ([]*Mirror, error) {
	found, err := k.Client.Resource(Resource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var all []*Mirror
	for n := range found.Items {
		m, err := read(&found.Items[n], nil)
		if err != nil {
			return nil, err
		}
		all = append(all, m)
	}
	return all, nil
}

// Get gives the newest there is of a mirror.
func (k Kube) Get(ctx context.Context, name string) (*Mirror, error) {
	return read(k.Client.Resource(Resource).Get(ctx, name, metav1.GetOptions{}))
}

// Create fails when there is one of this name.
func (k Kube) Create(ctx context.Context, m *Mirror) (*Mirror, error) {
	object, err := written(m)
	if err != nil {
		return nil, err
	}
	return read(k.Client.Resource(Resource).Create(ctx, object, metav1.CreateOptions{}))
}

// Update fails when the mirror was changed since it was read.
func (k Kube) Update(ctx context.Context, m *Mirror) (*Mirror, error) {
	object, err := written(m)
	if err != nil {
		return nil, err
	}
	return read(k.Client.Resource(Resource).Update(ctx, object, metav1.UpdateOptions{}))
}

// Delete forgets a mirror.
func (k Kube) Delete(ctx context.Context, name string) error {
	return k.Client.Resource(Resource).Delete(ctx, name, metav1.DeleteOptions{})
}
