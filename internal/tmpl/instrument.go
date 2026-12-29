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
	"strings"
	"text/template"
	"text/template/parse"
	"unicode"
	"unicode/utf8"
)

const (
	tickFuncName  = "__kcdTick"
	outFuncName   = "__kcdOut"
	rangeFuncName = "__kcdRange"
	// maxPackagePipeCommands caps nested commands inside one Tier 2 action or
	// branch condition so a single expression cannot bypass per-action ticks.
	maxPackagePipeCommands = 256
	// maxPackagePipeArgs caps cumulative command arguments inside one Tier 2
	// action or branch condition so builtin fanout (for example eq) stays bounded.
	maxPackagePipeArgs = 512
	// maxTemplateASTNodes caps total parsed AST nodes in a single template to
	// prevent source-to-AST heap amplification (such as repeated {{.}} actions).
	maxTemplateASTNodes = 50000
	// maxTemplateASTDepth caps nested template control-flow depth (if/with/range)
	// to bound recursive parsing, instrumentation, and execution stack usage.
	maxTemplateASTDepth = 256
	// maxTemplateParenDepth caps nested parenthesized pipelines inside any template
	// expression to bound recursive parsing, validation, cloning, and evaluation.
	maxTemplateParenDepth = 64
	// maxTemplateFieldChain caps chained dot field accesses (.a.b.c...) to match
	// maxTemplateDepth and bound AST slice memory, cloning, and evalFieldChain loops.
	maxTemplateFieldChain = maxTemplateDepth
	// maxTemplateVarDecls caps cumulative variable declarations (:=) inside one
	// template so Go text/template/parse's linear t.useVar scan stays strictly O(N).
	maxTemplateVarDecls = 256
	// maxReleaseVarDecls caps cumulative variable declarations in Tier 1 templates.
	maxReleaseVarDecls = 128
	// maxActionTokens caps intra-action tokens before text/template.Parse runs so
	// single-action pipeline or operand floods cannot amplify AST heap before validation.
	maxActionTokens = 1024
	// maxReleaseActionTokens caps intra-action tokens in Tier 1 templates.
	maxReleaseActionTokens = 256
	// maxReleaseTemplateTokens caps cumulative pre-parse tokens in one Tier 1 template.
	maxReleaseTemplateTokens = 4096
)

func isTemplateSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func isTemplateIdentRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func readTemplateIdent(src string, i int) (string, int) {
	start := i
	for i < len(src) {
		r, sz := utf8.DecodeRuneInString(src[i:])
		if !isTemplateIdentRune(r) {
			break
		}
		i += sz
	}
	return src[start:i], i
}

// skipTemplateLiteral advances past a Go template quoted, raw, or rune literal.
// It returns ok=false when the literal is unterminated (Go's parser aborts immediately).
func skipTemplateLiteral(src string, i int, quote byte) (int, bool) {
	i++ // skip opening quote
	if quote == '`' {
		idx := strings.IndexByte(src[i:], '`')
		if idx < 0 {
			return len(src), false
		}
		return i + idx + 1, true
	}
	for i < len(src) {
		c := src[i]
		if c == '\\' {
			if i+1 >= len(src) || src[i+1] == '\n' {
				return i, false
			}
			i += 2
			continue
		}
		if c == quote {
			return i + 1, true
		}
		if c == '\n' {
			return i, false
		}
		i++
	}
	return len(src), false
}

// precheckTemplateSyntax performs a linear O(N) pre-parse scan before Go's
// recursive-descent text/template.Parse runs so nested control blocks ({{if.}},
// {{else if.}}, {{with.}}, {{range.}}, {{block}}, {{define}}), deep parentheses,
// dense action/token floods, chained field floods, or excessive variable
// declarations fail deterministically with ErrLimit before stack, CPU, or AST
// heap growth can occur.
func precheckTemplateSyntax(src string, tier templateTier) error {
	maxTokens := maxTemplateASTNodes
	maxActTokens := maxActionTokens
	maxVarDecls := maxTemplateVarDecls
	if tier == tierRelease {
		maxTokens = maxReleaseTemplateTokens
		maxActTokens = maxReleaseActionTokens
		maxVarDecls = maxReleaseVarDecls
	}
	totalTokens := 0
	varDecls := 0
	controlDepth := 0
	var blockStack []int
	for i := 0; i < len(src); {
		rel := strings.Index(src[i:], "{{")
		if rel < 0 {
			return nil
		}
		i += rel + 2
		totalTokens++
		if totalTokens > maxTokens {
			return &limitError{msg: fmt.Sprintf("template exceeds the maximum of %d AST nodes", maxTokens)}
		}
		// Match Go text/template/parse/lex.go: optional left trim "- " before comment or action.
		if i+1 < len(src) && src[i] == '-' && isTemplateSpace(src[i+1]) {
			i++
			for i < len(src) && isTemplateSpace(src[i]) {
				i++
			}
		}
		if strings.HasPrefix(src[i:], "/*") {
			endIdx := strings.Index(src[i+2:], "*/")
			if endIdx < 0 {
				return nil
			}
			i += 2 + endIdx + 2
			for i < len(src) && isTemplateSpace(src[i]) {
				i++
			}
			if i < len(src) && src[i] == '-' {
				i++
			}
			if !strings.HasPrefix(src[i:], "}}") {
				return nil
			}
			i += 2
			continue
		}
		nextIdx, done, err := scanTemplateAction(
			src, i, &controlDepth, &blockStack,
			&totalTokens, &varDecls, precheckLimits{
				maxTokens:    maxTokens,
				maxActTokens: maxActTokens,
				maxVarDecls:  maxVarDecls,
			},
		)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		i = nextIdx
	}
	return nil
}

func chargePrecheckToken(actionTokens, totalTokens *int, maxActTokens, maxTokens int) error {
	*actionTokens++
	if *actionTokens > maxActTokens {
		return &limitError{msg: fmt.Sprintf("template action exceeds the maximum of %d tokens", maxActTokens)}
	}
	*totalTokens++
	if *totalTokens > maxTokens {
		return &limitError{msg: fmt.Sprintf("template exceeds the maximum of %d AST nodes", maxTokens)}
	}
	return nil
}

func isFieldStartRune(r rune) bool {
	return isTemplateIdentRune(r) && (r < '0' || r > '9')
}

func updatePrecheckControlDepth(src string, i int, controlDepth *int, blockStack *[]int) error {
	kw, afterKW := readTemplateIdent(src, i)
	switch kw {
	case "if", "with", "range", "block", "define":
		*blockStack = append(*blockStack, 1)
		*controlDepth++
	case "else":
		j := afterKW
		for j < len(src) && isTemplateSpace(src[j]) {
			j++
		}
		kw2, _ := readTemplateIdent(src, j)
		if kw2 == "if" || kw2 == "with" {
			*controlDepth++
			if len(*blockStack) > 0 {
				(*blockStack)[len(*blockStack)-1]++
			} else {
				*blockStack = append(*blockStack, 1)
			}
		}
	case "end":
		if len(*blockStack) > 0 {
			top := (*blockStack)[len(*blockStack)-1]
			*blockStack = (*blockStack)[:len(*blockStack)-1]
			*controlDepth -= top
		}
	}
	if *controlDepth > maxTemplateASTDepth {
		return &limitError{msg: fmt.Sprintf("template exceeds the maximum nesting depth of %d", maxTemplateASTDepth)}
	}
	return nil
}

func isActionWordStop(b byte) bool {
	return isTemplateSpace(b) || b == '"' || b == '\'' || b == '`' ||
		b == '(' || b == ')' || b == '|' || b == '}' || b == '$' || b == ':' || b == '=' || b == ','
}

func chargePrecheckVarDecl(varDecls *int, sawComma *bool, maxVarDecls int) error {
	inc := 1
	if *sawComma {
		inc = 2
	}
	*varDecls += inc
	if *varDecls > maxVarDecls {
		return &limitError{
			msg: fmt.Sprintf("template exceeds the maximum of %d variable declarations", maxVarDecls),
		}
	}
	*sawComma = false
	return nil
}

func scanTemplateWord(src string, i int) int {
	isNum := src[i] >= '0' && src[i] <= '9'
	i++
	for i < len(src) {
		b := src[i]
		if isActionWordStop(b) {
			break
		}
		if b == '.' {
			if isNum && i+1 < len(src) && src[i+1] >= '0' && src[i+1] <= '9' {
				i++
				continue
			}
			break
		}
		i++
	}
	return i
}

type precheckLimits struct {
	maxTokens    int
	maxActTokens int
	maxVarDecls  int
}

func scanTemplateAction(
	src string, i int, controlDepth *int, blockStack *[]int,
	totalTokens *int, varDecls *int, lim precheckLimits,
) (int, bool, error) {
	for i < len(src) && isTemplateSpace(src[i]) {
		i++
	}
	if err := updatePrecheckControlDepth(src, i, controlDepth, blockStack); err != nil {
		return i, true, err
	}
	parenDepth, actionTokens, fieldChain := 0, 0, 0
	sawComma := false
	charge := func() error {
		return chargePrecheckToken(&actionTokens, totalTokens, lim.maxActTokens, lim.maxTokens)
	}
	for i < len(src) {
		c := src[i]
		if isTemplateSpace(c) {
			fieldChain = 0
			i++
			continue
		}
		if c == '}' && i+1 < len(src) && src[i+1] == '}' {
			return i + 2, false, nil
		}
		if c == ')' {
			fieldChain = 0
			if parenDepth > 0 {
				parenDepth--
			}
			i++
			continue
		}
		if err := charge(); err != nil {
			return i, true, err
		}
		switch c {
		case '"', '\'', '`':
			fieldChain = 0
			next, ok := skipTemplateLiteral(src, i, c)
			if !ok {
				return next, true, nil
			}
			i = next
		case '(':
			fieldChain = 0
			parenDepth++
			if parenDepth > maxTemplateParenDepth {
				return i, true, &limitError{
					msg: fmt.Sprintf("template expression exceeds the maximum parenthesis depth of %d", maxTemplateParenDepth),
				}
			}
			i++
		case '|':
			fieldChain = 0
			i++
		case ':':
			fieldChain = 0
			if i+1 < len(src) && src[i+1] == '=' {
				if err := chargePrecheckVarDecl(varDecls, &sawComma, lim.maxVarDecls); err != nil {
					return i, true, err
				}
				i += 2
				continue
			}
			i++
		case '=':
			fieldChain = 0
			if err := chargePrecheckVarDecl(varDecls, &sawComma, lim.maxVarDecls); err != nil {
				return i, true, err
			}
			i++
		case '.':
			if i+1 < len(src) {
				r, _ := utf8.DecodeRuneInString(src[i+1:])
				if isFieldStartRune(r) {
					fieldChain++
					if fieldChain > maxTemplateFieldChain {
						return i, true, &limitError{
							msg: fmt.Sprintf("template field chain exceeds the maximum depth of %d", maxTemplateFieldChain),
						}
					}
					_, i = readTemplateIdent(src, i+1)
					continue
				}
			}
			fieldChain = 0
			i++
		case '$':
			fieldChain = 0
			_, i = readTemplateIdent(src, i+1)
		case ',':
			fieldChain = 0
			sawComma = true
			i++
		default:
			fieldChain = 0
			i = scanTemplateWord(src, i)
		}
	}
	return len(src), true, nil
}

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
func validateAndInstrument(t *template.Template, functions Functions) (operands, astNodes int, hasMutator bool, err error) {
	if len(t.Templates()) > 1 {
		return 0, 0, false, &limitError{msg: "sub-template definitions are not allowed"}
	}
	if t.Tree == nil || t.Root == nil {
		return 0, 0, false, nil
	}
	if functions.tier == tierRelease {
		if err := validateReleaseList(t.Tree, t.Root, functions.funcs, &operands, &astNodes, 0); err != nil {
			return 0, 0, false, err
		}
		return operands, astNodes, false, nil
	}
	mut, err := instrumentPackageList(t.Tree, t.Root, &astNodes, 0)
	if err != nil {
		return 0, 0, false, err
	}
	return 0, astNodes, mut, nil
}

func chargeASTNode(astNodes *int) error {
	*astNodes++
	if *astNodes > maxTemplateASTNodes {
		return &limitError{msg: fmt.Sprintf("template exceeds the maximum of %d AST nodes", maxTemplateASTNodes)}
	}
	return nil
}

func validateReleaseList(
	tree *parse.Tree, list *parse.ListNode, funcs template.FuncMap, operands, astNodes *int, depth int,
) error {
	if list == nil {
		return nil
	}
	if depth > maxTemplateASTDepth {
		return &limitError{msg: fmt.Sprintf("template exceeds the maximum nesting depth of %d", maxTemplateASTDepth)}
	}
	for _, node := range list.Nodes {
		if _, isText := node.(*parse.TextNode); !isText {
			if err := chargeASTNode(astNodes); err != nil {
				return err
			}
		}
		switch n := node.(type) {
		case *parse.TemplateNode:
			return &limitError{msg: "sub-template invocations are not allowed"}
		case *parse.BreakNode, *parse.ContinueNode:
			return &limitError{msg: "break and continue are not allowed"}
		case *parse.RangeNode:
			return &limitError{msg: "range loops are not allowed in Release parameter templates"}
		case *parse.ActionNode:
			if err := validateReleasePipe(n.Pipe, funcs, operands, astNodes, 0); err != nil {
				return err
			}
			if n.Pipe != nil && len(n.Pipe.Decl) == 0 && len(n.Pipe.Cmds) > 0 {
				n.Pipe.Cmds = append(n.Pipe.Cmds, newOutCommand(tree, n.Pos))
			}
		case *parse.IfNode:
			if err := validateReleasePipe(n.Pipe, funcs, operands, astNodes, 0); err != nil {
				return err
			}
			if err := validateReleaseList(tree, n.List, funcs, operands, astNodes, depth+1); err != nil {
				return err
			}
			if err := validateReleaseList(tree, n.ElseList, funcs, operands, astNodes, depth+1); err != nil {
				return err
			}
		case *parse.WithNode:
			if err := validateReleasePipe(n.Pipe, funcs, operands, astNodes, 0); err != nil {
				return err
			}
			if err := validateReleaseList(tree, n.List, funcs, operands, astNodes, depth+1); err != nil {
				return err
			}
			if err := validateReleaseList(tree, n.ElseList, funcs, operands, astNodes, depth+1); err != nil {
				return err
			}
		case *parse.ListNode:
			if err := validateReleaseList(tree, n, funcs, operands, astNodes, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkFieldChain(depth, extra int, astNodes, relOperands, pkgArgs *int) error {
	if depth > maxTemplateFieldChain {
		return &limitError{msg: fmt.Sprintf("template field chain exceeds the maximum depth of %d", maxTemplateFieldChain)}
	}
	for range extra {
		if err := chargeASTNode(astNodes); err != nil {
			return err
		}
		if relOperands != nil {
			if err := addReleaseOperand(relOperands); err != nil {
				return err
			}
		}
		if pkgArgs != nil {
			*pkgArgs++
			if *pkgArgs > maxPackagePipeArgs {
				return &limitError{msg: fmt.Sprintf("template expression exceeds the maximum of %d arguments", maxPackagePipeArgs)}
			}
		}
	}
	return nil
}

func validateReleasePipe(pipe *parse.PipeNode, funcs template.FuncMap, operands, astNodes *int, exprDepth int) error {
	if pipe == nil {
		return nil
	}
	if exprDepth > maxTemplateParenDepth {
		return &limitError{msg: fmt.Sprintf("template expression exceeds the maximum parenthesis depth of %d", maxTemplateParenDepth)}
	}
	for range pipe.Decl {
		if err := chargeASTNode(astNodes); err != nil {
			return err
		}
		if err := addReleaseOperand(operands); err != nil {
			return err
		}
	}
	for cmdIdx, cmd := range pipe.Cmds {
		if err := chargeASTNode(astNodes); err != nil {
			return err
		}
		if cmdIdx > 0 {
			if err := addReleaseOperand(operands); err != nil {
				return err
			}
		}
		for argIdx, arg := range cmd.Args {
			if err := chargeASTNode(astNodes); err != nil {
				return err
			}
			if err := validateReleaseArg(arg, funcs, operands, astNodes, exprDepth); err != nil {
				return err
			}
			if argIdx > 0 {
				if err := addReleaseOperand(operands); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateReleaseArg(node parse.Node, funcs template.FuncMap, operands, astNodes *int, exprDepth int) error {
	if node == nil {
		return nil
	}
	if exprDepth > maxTemplateParenDepth {
		return &limitError{msg: fmt.Sprintf("template expression exceeds the maximum parenthesis depth of %d", maxTemplateParenDepth)}
	}
	switch n := node.(type) {
	case *parse.IdentifierNode:
		if _, ok := funcs[n.Ident]; !ok && !releaseSafeBuiltins[n.Ident] {
			return &limitError{msg: fmt.Sprintf("builtin %q is not allowed in Release parameter templates", n.Ident)}
		}
	case *parse.FieldNode:
		if len(n.Ident) > 1 {
			if err := checkFieldChain(len(n.Ident), len(n.Ident)-1, astNodes, operands, nil); err != nil {
				return err
			}
		}
	case *parse.VariableNode:
		if len(n.Ident) > 1 {
			if err := checkFieldChain(len(n.Ident)-1, len(n.Ident)-1, astNodes, operands, nil); err != nil {
				return err
			}
		}
	case *parse.PipeNode:
		return validateReleasePipe(n, funcs, operands, astNodes, exprDepth+1)
	case *parse.ChainNode:
		if len(n.Field) > 0 {
			if err := checkFieldChain(len(n.Field), len(n.Field), astNodes, operands, nil); err != nil {
				return err
			}
		}
		return validateReleaseArg(n.Node, funcs, operands, astNodes, exprDepth+1)
	case *parse.CommandNode:
		for argIdx, arg := range n.Args {
			if err := chargeASTNode(astNodes); err != nil {
				return err
			}
			if err := validateReleaseArg(arg, funcs, operands, astNodes, exprDepth+1); err != nil {
				return err
			}
			if argIdx > 0 {
				if err := addReleaseOperand(operands); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func addReleaseOperand(operands *int) error {
	*operands++
	if *operands > maxReleaseOperands {
		return &limitError{msg: fmt.Sprintf("template exceeds the maximum of %d call operands", maxReleaseOperands)}
	}
	return nil
}

func validatePackagePipe(pipe *parse.PipeNode, astNodes *int) error {
	cmds, args := 0, 0
	return countPackagePipeNodes(pipe, &cmds, &args, astNodes, 0)
}

func countPackagePipeNodes(node parse.Node, cmds, args, astNodes *int, exprDepth int) error {
	if node == nil {
		return nil
	}
	if exprDepth > maxTemplateParenDepth {
		return &limitError{msg: fmt.Sprintf("template expression exceeds the maximum parenthesis depth of %d", maxTemplateParenDepth)}
	}
	switch n := node.(type) {
	case *parse.PipeNode:
		for range n.Decl {
			if err := chargeASTNode(astNodes); err != nil {
				return err
			}
		}
		for _, cmd := range n.Cmds {
			if err := countPackagePipeNodes(cmd, cmds, args, astNodes, exprDepth+1); err != nil {
				return err
			}
		}
	case *parse.CommandNode:
		if err := chargeASTNode(astNodes); err != nil {
			return err
		}
		*cmds++
		if *cmds > maxPackagePipeCommands {
			return &limitError{msg: fmt.Sprintf("template expression exceeds the maximum of %d commands", maxPackagePipeCommands)}
		}
		for argIdx, arg := range n.Args {
			if err := chargeASTNode(astNodes); err != nil {
				return err
			}
			if argIdx > 0 {
				*args++
				if *args > maxPackagePipeArgs {
					return &limitError{msg: fmt.Sprintf("template expression exceeds the maximum of %d arguments", maxPackagePipeArgs)}
				}
			}
			if err := countPackagePipeNodes(arg, cmds, args, astNodes, exprDepth); err != nil {
				return err
			}
		}
	case *parse.FieldNode:
		if len(n.Ident) > 1 {
			return checkFieldChain(len(n.Ident), len(n.Ident)-1, astNodes, nil, args)
		}
	case *parse.VariableNode:
		if len(n.Ident) > 1 {
			return checkFieldChain(len(n.Ident)-1, len(n.Ident)-1, astNodes, nil, args)
		}
	case *parse.ChainNode:
		if len(n.Field) > 0 {
			if err := checkFieldChain(len(n.Field), len(n.Field), astNodes, nil, args); err != nil {
				return err
			}
		}
		return countPackagePipeNodes(n.Node, cmds, args, astNodes, exprDepth+1)
	}
	return nil
}

func instrumentPackageList(tree *parse.Tree, list *parse.ListNode, astNodes *int, depth int) (bool, error) {
	if list == nil {
		return false, nil
	}
	if depth > maxTemplateASTDepth {
		return false, &limitError{msg: fmt.Sprintf("template exceeds the maximum nesting depth of %d", maxTemplateASTDepth)}
	}
	hasMutator := false
	out := make([]parse.Node, 0, len(list.Nodes)*2)
	for _, node := range list.Nodes {
		if _, isText := node.(*parse.TextNode); !isText {
			if err := chargeASTNode(astNodes); err != nil {
				return false, err
			}
		}
		switch n := node.(type) {
		case *parse.TemplateNode:
			return false, &limitError{msg: "sub-template invocations are not allowed"}
		case *parse.BreakNode, *parse.ContinueNode:
			return false, &limitError{msg: "break and continue are not allowed"}
		case *parse.ActionNode:
			if err := validatePackagePipe(n.Pipe, astNodes); err != nil {
				return false, err
			}
			if pipeHasMutator(n.Pipe) {
				hasMutator = true
			}
			if n.Pipe != nil && len(n.Pipe.Decl) == 0 && len(n.Pipe.Cmds) > 0 {
				n.Pipe.Cmds = append(n.Pipe.Cmds, newOutCommand(tree, n.Pos))
			}
			out = append(out, newTickAction(tree, n.Pos), n)
		case *parse.RangeNode:
			mut, err := instrumentPackageBranch(tree, n.Pipe, n.List, n.ElseList, n.Pos, true, astNodes, depth+1)
			if err != nil {
				return false, err
			}
			if n.Pipe != nil && len(n.Pipe.Cmds) > 0 {
				lastCmd := n.Pipe.Cmds[len(n.Pipe.Cmds)-1]
				lastPos := lastCmd.Pos
				if len(lastCmd.Args) > 0 {
					lastPos = lastCmd.Args[0].Position()
				}
				n.Pipe.Cmds = append(n.Pipe.Cmds, newRangeCommand(tree, lastPos))
			}
			hasMutator = hasMutator || mut
			out = append(out, newTickAction(tree, n.Pos), n)
		case *parse.IfNode:
			mut, err := instrumentPackageBranch(tree, n.Pipe, n.List, n.ElseList, n.Pos, false, astNodes, depth+1)
			if err != nil {
				return false, err
			}
			hasMutator = hasMutator || mut
			out = append(out, newTickAction(tree, n.Pos), n)
		case *parse.WithNode:
			mut, err := instrumentPackageBranch(tree, n.Pipe, n.List, n.ElseList, n.Pos, false, astNodes, depth+1)
			if err != nil {
				return false, err
			}
			hasMutator = hasMutator || mut
			out = append(out, newTickAction(tree, n.Pos), n)
		case *parse.ListNode:
			mut, err := instrumentPackageList(tree, n, astNodes, depth+1)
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
	tree *parse.Tree, pipe *parse.PipeNode, body, elseList *parse.ListNode, pos parse.Pos, tickBody bool, astNodes *int, depth int,
) (bool, error) {
	if err := validatePackagePipe(pipe, astNodes); err != nil {
		return false, err
	}
	mut := pipeHasMutator(pipe)
	mutBody, err := instrumentPackageList(tree, body, astNodes, depth)
	if err != nil {
		return false, err
	}
	mutElse, err := instrumentPackageList(tree, elseList, astNodes, depth)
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

func newRangeCommand(tree *parse.Tree, pos parse.Pos) *parse.CommandNode {
	ident := parse.NewIdentifier(rangeFuncName).SetPos(pos).SetTree(tree)
	return &parse.CommandNode{
		NodeType: parse.NodeCommand,
		Pos:      pos,
		Args:     []parse.Node{ident},
	}
}
