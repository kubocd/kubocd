/*
Copyright 2026 Kubotal

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tmpl

import (
	"fmt"
	"text/template"
	"text/template/parse"
)

const (
	tickFuncName = "__kcdTick"
	outFuncName  = "__kcdOut"
)

// releaseSafeBuiltins is the strict allowlist of Go text/template builtins
// permitted in Tier 1 Release parameter templates. Escapers (html, js,
// urlquery), slice, and call are excluded by allowlist.
var releaseSafeBuiltins = map[string]bool{
	"and":   true,
	"or":    true,
	"not":   true,
	"eq":    true,
	"ne":    true,
	"lt":    true,
	"le":    true,
	"gt":    true,
	"ge":    true,
	"len":   true,
	"index": true,
}

// validateAndInstrument enforces structural AST rules on both template tiers.
// Both tiers ban sub-template definitions and invocations (define, block,
// template) as well as break and continue. Tier 1 (ReleaseFunctions) enforces
// a loop-free, allowlisted AST and counts dynamic call operands. Tier 2
// (PackageFunctions) injects lightweight tick checks and output size guards.
func validateAndInstrument(t *template.Template, functions Functions) (operands int, hasMutator bool, err error) {
	if len(t.Templates()) > 1 {
		return 0, false, &limitError{msg: "sub-template definitions are not allowed"}
	}
	if t.Tree == nil || t.Root == nil {
		return 0, false, nil
	}
	if functions.tier == tierRelease {
		if err := validateReleaseList(t.Root, functions.funcs, &operands); err != nil {
			return 0, false, err
		}
		return operands, false, nil
	}
	mut, err := instrumentPackageList(t.Tree, t.Root)
	if err != nil {
		return 0, false, err
	}
	return 0, mut, nil
}

func validateReleaseList(list *parse.ListNode, funcs template.FuncMap, operands *int) error {
	if list == nil {
		return nil
	}
	for _, node := range list.Nodes {
		switch n := node.(type) {
		case *parse.TemplateNode:
			return &limitError{msg: "sub-template invocations are not allowed"}
		case *parse.BreakNode, *parse.ContinueNode:
			return &limitError{msg: "break and continue are not allowed"}
		case *parse.RangeNode:
			return &limitError{msg: "range loops are not allowed in Release parameter templates"}
		case *parse.ActionNode:
			if err := validateReleasePipe(n.Pipe, funcs, operands); err != nil {
				return err
			}
		case *parse.IfNode:
			if err := validateReleasePipe(n.Pipe, funcs, operands); err != nil {
				return err
			}
			if err := validateReleaseList(n.List, funcs, operands); err != nil {
				return err
			}
			if err := validateReleaseList(n.ElseList, funcs, operands); err != nil {
				return err
			}
		case *parse.WithNode:
			if err := validateReleasePipe(n.Pipe, funcs, operands); err != nil {
				return err
			}
			if err := validateReleaseList(n.List, funcs, operands); err != nil {
				return err
			}
			if err := validateReleaseList(n.ElseList, funcs, operands); err != nil {
				return err
			}
		case *parse.ListNode:
			if err := validateReleaseList(n, funcs, operands); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateReleasePipe(pipe *parse.PipeNode, funcs template.FuncMap, operands *int) error {
	if pipe == nil {
		return nil
	}
	for cmdIdx, cmd := range pipe.Cmds {
		if cmdIdx > 0 {
			if err := addReleaseOperand(operands); err != nil {
				return err
			}
		}
		for argIdx, arg := range cmd.Args {
			if err := validateReleaseArg(arg, funcs, operands); err != nil {
				return err
			}
			if argIdx > 0 && isNonLiteralOperand(arg) {
				if err := addReleaseOperand(operands); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateReleaseArg(node parse.Node, funcs template.FuncMap, operands *int) error {
	if node == nil {
		return nil
	}
	switch n := node.(type) {
	case *parse.IdentifierNode:
		if _, ok := funcs[n.Ident]; !ok && !releaseSafeBuiltins[n.Ident] {
			return &limitError{msg: fmt.Sprintf("builtin %q is not allowed in Release parameter templates", n.Ident)}
		}
	case *parse.PipeNode:
		return validateReleasePipe(n, funcs, operands)
	case *parse.ChainNode:
		return validateReleaseArg(n.Node, funcs, operands)
	case *parse.CommandNode:
		for argIdx, arg := range n.Args {
			if err := validateReleaseArg(arg, funcs, operands); err != nil {
				return err
			}
			if argIdx > 0 && isNonLiteralOperand(arg) {
				if err := addReleaseOperand(operands); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func isNonLiteralOperand(node parse.Node) bool {
	switch node.(type) {
	case *parse.VariableNode, *parse.FieldNode, *parse.ChainNode, *parse.PipeNode, *parse.DotNode:
		return true
	default:
		return false
	}
}

func addReleaseOperand(operands *int) error {
	*operands++
	if *operands > maxReleaseOperands {
		return &limitError{msg: fmt.Sprintf("template exceeds the maximum of %d dynamic operands", maxReleaseOperands)}
	}
	return nil
}

func instrumentPackageList(tree *parse.Tree, list *parse.ListNode) (bool, error) {
	if list == nil {
		return false, nil
	}
	hasMutator := false
	out := make([]parse.Node, 0, len(list.Nodes)*2)
	for _, node := range list.Nodes {
		switch n := node.(type) {
		case *parse.TemplateNode:
			return false, &limitError{msg: "sub-template invocations are not allowed"}
		case *parse.BreakNode, *parse.ContinueNode:
			return false, &limitError{msg: "break and continue are not allowed"}
		case *parse.ActionNode:
			if pipeHasMutator(n.Pipe) {
				hasMutator = true
			}
			if n.Pipe != nil && len(n.Pipe.Decl) == 0 && len(n.Pipe.Cmds) > 0 {
				n.Pipe.Cmds = append(n.Pipe.Cmds, newOutCommand(tree, n.Pos))
			}
			out = append(out, newTickAction(tree, n.Pos), n)
		case *parse.RangeNode:
			mut, err := instrumentPackageBranch(tree, n.Pipe, n.List, n.ElseList, n.Pos, true)
			if err != nil {
				return false, err
			}
			hasMutator = hasMutator || mut
			out = append(out, newTickAction(tree, n.Pos), n)
		case *parse.IfNode:
			mut, err := instrumentPackageBranch(tree, n.Pipe, n.List, n.ElseList, n.Pos, false)
			if err != nil {
				return false, err
			}
			hasMutator = hasMutator || mut
			out = append(out, newTickAction(tree, n.Pos), n)
		case *parse.WithNode:
			mut, err := instrumentPackageBranch(tree, n.Pipe, n.List, n.ElseList, n.Pos, false)
			if err != nil {
				return false, err
			}
			hasMutator = hasMutator || mut
			out = append(out, newTickAction(tree, n.Pos), n)
		case *parse.ListNode:
			mut, err := instrumentPackageList(tree, n)
			if err != nil {
				return false, err
			}
			hasMutator = hasMutator || mut
			out = append(out, n)
		default:
			out = append(out, n)
		}
	}
	list.Nodes = out
	return hasMutator, nil
}

func instrumentPackageBranch(
	tree *parse.Tree, pipe *parse.PipeNode, body, elseList *parse.ListNode, pos parse.Pos, tickBody bool,
) (bool, error) {
	mut := pipeHasMutator(pipe)
	mutBody, err := instrumentPackageList(tree, body)
	if err != nil {
		return false, err
	}
	mutElse, err := instrumentPackageList(tree, elseList)
	if err != nil {
		return false, err
	}
	if tickBody && body != nil {
		body.Nodes = append([]parse.Node{newTickAction(tree, pos)}, body.Nodes...)
	}
	return mut || mutBody || mutElse, nil
}

func pipeHasMutator(pipe *parse.PipeNode) bool {
	if pipe == nil {
		return false
	}
	for _, cmd := range pipe.Cmds {
		if nodeHasMutator(cmd) {
			return true
		}
	}
	return false
}

func nodeHasMutator(node parse.Node) bool {
	if node == nil {
		return false
	}
	switch n := node.(type) {
	case *parse.IdentifierNode:
		return n.Ident == "set"
	case *parse.PipeNode:
		return pipeHasMutator(n)
	case *parse.CommandNode:
		for _, arg := range n.Args {
			if nodeHasMutator(arg) {
				return true
			}
		}
	case *parse.ChainNode:
		return nodeHasMutator(n.Node)
	case *parse.ActionNode:
		return pipeHasMutator(n.Pipe)
	case *parse.ListNode:
		for _, child := range n.Nodes {
			if nodeHasMutator(child) {
				return true
			}
		}
	}
	return false
}

func newTickAction(tree *parse.Tree, pos parse.Pos) *parse.ActionNode {
	ident := parse.NewIdentifier(tickFuncName).SetPos(pos).SetTree(tree)
	cmd := &parse.CommandNode{
		NodeType: parse.NodeCommand,
		Pos:      pos,
		Args:     []parse.Node{ident},
	}
	pipe := &parse.PipeNode{
		NodeType: parse.NodePipe,
		Pos:      pos,
		Cmds:     []*parse.CommandNode{cmd},
	}
	return &parse.ActionNode{
		NodeType: parse.NodeAction,
		Pos:      pos,
		Pipe:     pipe,
	}
}

func newOutCommand(tree *parse.Tree, pos parse.Pos) *parse.CommandNode {
	ident := parse.NewIdentifier(outFuncName).SetPos(pos).SetTree(tree)
	return &parse.CommandNode{
		NodeType: parse.NodeCommand,
		Pos:      pos,
		Args:     []parse.Node{ident},
	}
}
