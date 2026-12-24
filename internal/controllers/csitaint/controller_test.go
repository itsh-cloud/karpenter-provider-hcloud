package csitaint

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/itsh-cloud/karpenter-provider-hcloud/api/v1alpha1"
)

const nodeName = "node-a"

var (
	csiTaint          = corev1.Taint{Key: v1alpha1.TaintCSINotReady, Effect: corev1.TaintEffectNoSchedule}
	csiTaintNoExecute = corev1.Taint{Key: v1alpha1.TaintCSINotReady, Effect: corev1.TaintEffectNoExecute}
	cniTaint          = corev1.Taint{Key: "example.com/cni-not-ready", Effect: corev1.TaintEffectNoSchedule}
	kubeletTaint      = corev1.Taint{Key: corev1.TaintNodeMemoryPressure, Effect: corev1.TaintEffectNoSchedule}
)

func newNode(taints ...corev1.Taint) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{karpv1.NodePoolLabelKey: "default"}},
		Spec:       corev1.NodeSpec{Taints: taints},
	}
}

func newCSINode(drivers ...string) *storagev1.CSINode {
	csiNode := &storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
	for _, d := range drivers {
		csiNode.Spec.Drivers = append(csiNode.Spec.Drivers, storagev1.CSINodeDriver{Name: d, NodeID: "1"})
	}
	return csiNode
}

// runReconcile goes through the same adapter Register uses, so a node is looked
// up by name as it is when a CSINode event enqueues it.
func runReconcile(t *testing.T, c client.Client) reconcile.Result {
	t.Helper()
	res, err := reconcile.AsReconciler(c, NewController(c)).Reconcile(context.Background(),
		reconcile.Request{NamespacedName: types.NamespacedName{Name: nodeName}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func getTaints(t *testing.T, c client.Client) []corev1.Taint {
	t.Helper()
	var node corev1.Node
	if err := c.Get(context.Background(), types.NamespacedName{Name: nodeName}, &node); err != nil {
		t.Fatalf("get node: %v", err)
	}
	return node.Spec.Taints
}

func TestReconcile(t *testing.T) {
	unmanaged := newNode(csiTaint)
	unmanaged.Labels = nil

	now := metav1.Now()
	deleting := newNode(csiTaint)
	deleting.Finalizers = []string{karpv1.TerminationFinalizer}
	deleting.DeletionTimestamp = &now

	tests := []struct {
		name    string
		node    *corev1.Node
		csiNode *storagev1.CSINode
		want    []corev1.Taint
	}{
		{
			name:    "driver registered removes only the CSI taint",
			node:    newNode(cniTaint, csiTaint, kubeletTaint),
			csiNode: newCSINode("other.csi.example.com", v1alpha1.CSIDriver),
			want:    []corev1.Taint{cniTaint, kubeletTaint},
		},
		{
			name:    "every effect of the taint goes",
			node:    newNode(csiTaint, cniTaint, csiTaintNoExecute),
			csiNode: newCSINode(v1alpha1.CSIDriver),
			want:    []corev1.Taint{cniTaint},
		},
		{
			name:    "no driver registered keeps it",
			node:    newNode(csiTaint),
			csiNode: newCSINode(),
			want:    []corev1.Taint{csiTaint},
		},
		{
			name:    "another driver registered keeps it",
			node:    newNode(csiTaint),
			csiNode: newCSINode("other.csi.example.com"),
			want:    []corev1.Taint{csiTaint},
		},
		{
			name: "missing CSINode keeps it",
			node: newNode(csiTaint),
			want: []corev1.Taint{csiTaint},
		},
		{
			name:    "a node Karpenter does not manage is left alone",
			node:    unmanaged,
			csiNode: newCSINode(v1alpha1.CSIDriver),
			want:    []corev1.Taint{csiTaint},
		},
		{
			name:    "a node being deleted is left alone",
			node:    deleting,
			csiNode: newCSINode(v1alpha1.CSIDriver),
			want:    []corev1.Taint{csiTaint},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(tt.node)
			if tt.csiNode != nil {
				b = b.WithObjects(tt.csiNode)
			}
			c := b.Build()

			runReconcile(t, c)
			if got := getTaints(t, c); !slices.Equal(got, tt.want) {
				t.Errorf("taints = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestMissingNodeIsNotAnError: a CSINode can outlive its node, and its events
// still enqueue the name.
func TestMissingNodeIsNotAnError(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(newCSINode(v1alpha1.CSIDriver)).Build()
	runReconcile(t, c)
}

// TestConcurrentTaintSurvives: the patch replaces the whole taint list, so a
// taint another writer adds between the read and the patch has to turn it into
// a conflict and a retry.
func TestConcurrentTaintSurvives(t *testing.T) {
	raced := false
	c := fake.NewClientBuilder().
		WithScheme(clientgoscheme.Scheme).
		WithObjects(newNode(csiTaint), newCSINode(v1alpha1.CSIDriver)).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, w client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if !raced {
					raced = true
					var node corev1.Node
					if err := w.Get(ctx, client.ObjectKeyFromObject(obj), &node); err != nil {
						return err
					}
					node.Spec.Taints = append(node.Spec.Taints, kubeletTaint)
					if err := w.Update(ctx, &node); err != nil {
						return err
					}
				}
				return w.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	if res := runReconcile(t, c); res.RequeueAfter == 0 {
		t.Error("a conflicting write did not requeue")
	}
	if got, want := getTaints(t, c), []corev1.Taint{csiTaint, kubeletTaint}; !slices.Equal(got, want) {
		t.Fatalf("taints after the conflict = %v, want %v", got, want)
	}

	runReconcile(t, c)
	if got, want := getTaints(t, c), []corev1.Taint{kubeletTaint}; !slices.Equal(got, want) {
		t.Errorf("taints after the retry = %v, want %v", got, want)
	}
}
