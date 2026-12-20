package tql

import (
	"bytes"
	"fmt"

	"github.com/vasileknik76/tql/internal/editmodel"
	"github.com/vasileknik76/tql/internal/query"
	"github.com/vasileknik76/tql/syntax"
)

// Apply executes structured commands in order, committing only if every command
// succeeds. Commands are constructed with package edit (or syntax). Paths resolve
// against the result of the previous command. An empty list changes nothing.
func (d *Document) Apply(operations ...syntax.Operation) (*Result, error) {
	if d == nil || d.root == nil || d.format == nil {
		return nil, fmt.Errorf("uninitialized document")
	}
	for i, op := range operations {
		if err := editmodel.Validate(op); err != nil {
			return nil, operationError(i, op, err)
		}
	}
	work := &Document{source: d.source, root: d.root, format: d.format}
	for i := 0; i < len(operations); {
		plan := work.planApplyBatch(operations, i)
		if plan.err != nil {
			return nil, operationError(plan.errIndex, operations[plan.errIndex], plan.err)
		}
		if len(plan.actions) >= 2 {
			applied, errIndex, err := work.applyBatch(plan.actions)
			if err != nil {
				return nil, operationError(errIndex, operations[errIndex], err)
			}
			if applied {
				i = plan.end
				continue
			}
		}
		if len(plan.actions) == 0 && plan.end == i {
			if err := work.applyOperation(operations[i]); err != nil {
				return nil, operationError(i, operations[i], err)
			}
			i++
			continue
		}
		for j := i; j < plan.end; j++ {
			if err := work.applyOperation(operations[j]); err != nil {
				return nil, operationError(j, operations[j], err)
			}
		}
		i = plan.end
	}
	result := &Result{Values: []any{}, Bytes: bytes.Clone(work.source), Changed: !bytes.Equal(d.source, work.source)}
	if len(operations) > 0 {
		d.source, d.root = work.source, work.root
	}
	return result, nil
}

// applyAction is one independent replacement or deletion planned against the
// current document snapshot.
type applyAction struct {
	index int
	op    string
	node  *syntax.Node
	path  address
	value any
}

type applyBatchPlan struct {
	actions  []applyAction
	end      int
	err      error
	errIndex int
}

func (d *Document) planApplyBatch(operations []syntax.Operation, start int) applyBatchPlan {
	plan := applyBatchPlan{end: start}
	paths := &applyPathNode{}
	for i := start; i < len(operations); i++ {
		steps := editmodel.Steps(operations[i].Path())
		a := stepsAddress(steps)
		// Two operations whose paths overlap cannot share a snapshot. An
		// earlier operation may change a target used by the later one.
		if paths.overlaps(a) {
			break
		}
		action, status, err := d.classifyApplyOperation(operations[i])
		if err != nil {
			plan.err, plan.errIndex = err, i
			return plan
		}
		switch status {
		case applySkip:
			plan.end = i + 1
			continue
		case applySequential:
			return plan
		}
		action.index = i
		paths.insert(a)
		plan.actions = append(plan.actions, action)
		plan.end = i + 1
	}
	return plan
}

type applyStatus uint8

const (
	applyIndependent applyStatus = iota
	applySkip
	applySequential
)

func (d *Document) classifyApplyOperation(op syntax.Operation) (applyAction, applyStatus, error) {
	steps := editmodel.Steps(op.Path())
	n, err := typedTarget(d.root, steps)
	if err != nil {
		return applyAction{}, applySequential, err
	}
	if op.Kind() == syntax.DelOperation {
		if n == nil {
			return applyAction{}, applySkip, nil
		}
		// Removing an array element shifts the indexes of later operations.
		if len(steps) > 0 && steps[len(steps)-1].Array {
			return applyAction{}, applySequential, nil
		}
		a, err := addr(d.root, n)
		if err != nil {
			return applyAction{}, applySequential, err
		}
		return applyAction{op: "delete", node: n, path: a}, applyIndependent, nil
	}
	v := op.Value()
	if n == nil {
		// Creation may need new parents or insertions into missing containers.
		return applyAction{}, applySequential, nil
	}
	if query.EqualNodeValue(n, v) {
		return applyAction{}, applySkip, nil
	}
	a, err := addr(d.root, n)
	if err != nil {
		return applyAction{}, applySequential, err
	}
	return applyAction{op: "replace", node: n, path: a, value: v}, applyIndependent, nil
}

// applyBatch commits independent replacements and object-member deletions when
// all planned format edits share one source snapshot. A false result leaves the
// document untouched so sequential processing can handle overlapping format
// envelopes, separator conflicts, or structural dependencies.
func (d *Document) applyBatch(actions []applyAction) (bool, int, error) {
	var edits []syntax.Edit
	expected := d.root.Interface()
	for _, action := range actions {
		var planned []syntax.Edit
		var err error
		switch action.op {
		case "replace":
			planned, err = d.format.Replace(d.source, d.root, action.node, action.value)
		case "delete":
			planned, err = d.format.Delete(d.source, d.root, action.node)
		}
		if err != nil {
			return false, action.index, err
		}
		edits = append(edits, planned...)
		expected = semanticChange(expected, action.op, action.path, "", action.value)
	}
	source, err := syntax.Apply(d.source, edits)
	if err != nil {
		return false, 0, nil //nolint:nilerr // A rejected batch falls back to sequential edits.
	}
	root, err := d.format.Parse(source)
	if err != nil || root == nil {
		return false, 0, nil //nolint:nilerr // Invalid batch output falls back to sequential edits.
	}
	syntax.Link(root)
	if !query.EqualNodeValue(root, expected) {
		return false, 0, nil
	}
	d.source, d.root = source, root
	return true, 0, nil
}

func stepsAddress(steps []editmodel.Step) address {
	a := make(address, len(steps))
	for i, s := range steps {
		a[i] = segment{key: s.Key, index: s.Index, array: s.Array}
	}
	return a
}

// applyPathNode is a prefix trie used to reject overlapping paths in O(path
// length) time while scanning a batch.
type applyPathNode struct {
	terminal bool
	children map[segment]*applyPathNode
}

func (n *applyPathNode) overlaps(path address) bool {
	if n.terminal {
		return true
	}
	current := n
	for _, s := range path {
		if current.terminal {
			return true
		}
		if current.children == nil {
			return false
		}
		next := current.children[s]
		if next == nil {
			return false
		}
		current = next
	}
	return current.terminal || len(current.children) > 0
}

func (n *applyPathNode) insert(path address) {
	current := n
	for _, s := range path {
		if current.children == nil {
			current.children = make(map[segment]*applyPathNode)
		}
		next := current.children[s]
		if next == nil {
			next = &applyPathNode{}
			current.children[s] = next
		}
		current = next
	}
	current.terminal = true
}

func operationError(index int, op syntax.Operation, err error) error {
	return fmt.Errorf("operation %d (%s %s): %w", index, op.Kind(), op.Path(), err)
}

func (d *Document) applyOperation(op syntax.Operation) error {
	steps := editmodel.Steps(op.Path())
	n, err := typedTarget(d.root, steps)
	if err != nil {
		return err
	}
	if op.Kind() == syntax.DelOperation {
		if n == nil {
			return nil
		}
		return d.mutate("delete", n, "", nil)
	}
	v := op.Value()
	if n != nil {
		if query.EqualNodeValue(n, v) {
			return nil
		}
		return d.mutate("replace", n, "", v)
	}
	path := make([]query.Step, len(steps))
	for i, step := range steps {
		if step.Array {
			path[i] = query.Step{Kind: "index", Index: step.Index}
		} else {
			path[i] = query.Step{Kind: "key", Key: step.Key}
		}
	}
	return d.createFrom(nil, d.root, path, v)
}

func typedTarget(n *syntax.Node, steps []editmodel.Step) (*syntax.Node, error) {
	for _, step := range steps {
		if n == nil || n.Kind == syntax.Null {
			return nil, nil
		}
		if step.Array {
			if n.Kind != syntax.Array {
				return nil, fmt.Errorf("cannot index %s", n.Kind)
			}
			if step.Index >= len(n.Items) {
				return nil, nil
			}
			n = n.Items[step.Index]
		} else {
			if n.Kind != syntax.Object {
				return nil, fmt.Errorf("cannot access field %q on %s", step.Key, n.Kind)
			}
			n = n.Get(step.Key)
		}
	}
	return n, nil
}
