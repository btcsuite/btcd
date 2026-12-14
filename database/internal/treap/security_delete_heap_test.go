package treap

import "testing"

// deleteHeapTestTree gives the root two children with distinct priorities.
// Rotating the larger child up first leaves it above the smaller one.
func deleteHeapTestTree() *treapNode {
	return &treapNode{
		key:      []byte{2},
		value:    []byte{2},
		priority: 1,
		left: &treapNode{
			key:      []byte{1},
			value:    []byte{1},
			priority: 2,
		},
		right: &treapNode{
			key:      []byte{3},
			value:    []byte{3},
			priority: 3,
		},
	}
}

// requireMinHeap checks the priority order retained after a deletion.
func requireMinHeap(t *testing.T, node *treapNode) {
	t.Helper()
	if node == nil {
		return
	}
	for _, child := range []*treapNode{node.left, node.right} {
		if child == nil {
			continue
		}
		if node.priority > child.priority {
			t.Fatalf("priority %d is above smaller child %d",
				node.priority, child.priority)
		}
		requireMinHeap(t, child)
	}
}

// TestDeletePreservesMinHeap checks both treaps after removing a node with
// two children. The immutable tree is used by ffldb's transaction cache.
func TestDeletePreservesMinHeap(t *testing.T) {
	t.Run("immutable", func(t *testing.T) {
		root := deleteHeapTestTree()
		size := nodeSize(root) + nodeSize(root.left) + nodeSize(root.right)
		tree := newImmutable(root, 3, size).Delete([]byte{2})
		if tree.Len() != 2 || tree.Has([]byte{2}) ||
			!tree.Has([]byte{1}) || !tree.Has([]byte{3}) {

			t.Fatal("delete did not retain the other keys")
		}
		requireMinHeap(t, tree.root)
	})

	t.Run("mutable", func(t *testing.T) {
		root := deleteHeapTestTree()
		size := nodeSize(root) + nodeSize(root.left) + nodeSize(root.right)
		tree := &Mutable{root: root, count: 3, totalSize: size}
		tree.Delete([]byte{2})
		if tree.Len() != 2 || tree.Has([]byte{2}) ||
			!tree.Has([]byte{1}) || !tree.Has([]byte{3}) {

			t.Fatal("delete did not retain the other keys")
		}
		requireMinHeap(t, tree.root)
	})
}
