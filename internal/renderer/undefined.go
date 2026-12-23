package renderer

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"text/template/parse"
)

// tolerantFuncs accept missing values by design, so their arguments are not reported.
var tolerantFuncs = map[string]bool{
	"default": true, "coalesce": true, "empty": true, "hasKey": true,
	"and": true, "or": true, "not": true,
}

// undefinedChecker walks parsed templates and records .Values references that
// have no value.
//
// shortcut: blocks whose condition cannot be evaluated here (variables,
// .Capabilities, gt, ...) are skipped, upgrade by teaching call() more functions.
type undefinedChecker struct {
	values    map[string]interface{}
	subcharts map[string]bool // their default values are not in values
	texts     map[string]string
	trees     map[string]*parse.Tree
	entered   map[string]bool
	reported  map[string]bool
	undefined []string
}

// findUndefinedValues returns the undefined values used by the chart's
// templates, and any errors reading or parsing them.
func findUndefinedValues(chartPath string, values map[string]interface{}, subcharts map[string]bool) ([]string, []string) {
	c := &undefinedChecker{
		values:    values,
		subcharts: subcharts,
		texts:     map[string]string{},
		trees:     map[string]*parse.Tree{},
		entered:   map[string]bool{},
		reported:  map[string]bool{},
	}
	var roots []*parse.Tree
	var errors []string

	templatesDir := filepath.Join(chartPath, "templates")
	if _, err := os.Stat(templatesDir); os.IsNotExist(err) {
		return nil, nil
	}

	// The callback never returns an error, so neither does WalkDir.
	_ = filepath.WalkDir(templatesDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			errors = append(errors, fmt.Sprintf("Error accessing file %s: %v", path, walkErr))
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			errors = append(errors, fmt.Sprintf("Error reading template file %s: %v", path, err))
			return nil
		}

		defined := map[string]*parse.Tree{}
		tree := parse.New(path)
		tree.Mode = parse.SkipFuncCheck
		if tree, err = tree.Parse(string(data), "", "", defined); err != nil {
			errors = append(errors, fmt.Sprintf("Error parsing template file %s: %v", path, err))
			return nil
		}
		c.texts[path] = string(data)
		for name, t := range defined {
			c.trees[name] = t
		}
		// Helm does not render files starting with "_", they only hold helpers.
		if !strings.HasPrefix(entry.Name(), "_") {
			roots = append(roots, tree)
		}
		return nil
	})

	for _, tree := range roots {
		c.walk(tree, tree.Root)
	}
	return c.undefined, errors
}

func (c *undefinedChecker) walk(tree *parse.Tree, node parse.Node) {
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, child := range n.Nodes {
				c.walk(tree, child)
			}
		}
	case *parse.ActionNode:
		// `$x := .Values.x` prints nothing, so a missing value is harmless here.
		c.walkArg(tree, n.Pipe, len(n.Pipe.Decl) > 0)
	case *parse.TemplateNode:
		if n.Pipe != nil {
			c.walkArg(tree, n.Pipe, false)
		}
		c.enter(n.Name)
	case *parse.IfNode:
		c.walkBranch(tree, &n.BranchNode)
	case *parse.WithNode:
		c.walkBranch(tree, &n.BranchNode)
	case *parse.RangeNode:
		c.walkBranch(tree, &n.BranchNode)
	}
}

func (c *undefinedChecker) walkBranch(tree *parse.Tree, n *parse.BranchNode) {
	c.walkArg(tree, n.Pipe, true)
	condition, known := c.eval(n.Pipe)
	if !known {
		return
	}
	if truthy(condition) {
		c.walk(tree, n.List)
	} else {
		c.walk(tree, n.ElseList)
	}
}

// walkArg reports undefined values in an expression, unless tolerant is set,
// and follows the named templates it includes.
func (c *undefinedChecker) walkArg(tree *parse.Tree, node parse.Node, tolerant bool) {
	switch n := node.(type) {
	case *parse.PipeNode:
		for _, cmd := range n.Cmds {
			tolerant = tolerant || tolerantFuncs[funcName(cmd)]
		}
		for _, cmd := range n.Cmds {
			for _, arg := range cmd.Args {
				c.walkArg(tree, arg, tolerant)
			}
			if funcName(cmd) == "include" && len(cmd.Args) > 1 {
				if name, ok := cmd.Args[1].(*parse.StringNode); ok {
					c.enter(name.Text)
				}
			}
		}
	case *parse.ChainNode:
		c.walkArg(tree, n.Node, tolerant)
	case *parse.FieldNode, *parse.VariableNode:
		path := valuesPath(node)
		if tolerant || len(path) == 0 {
			return
		}
		if value, known := c.lookup(path); known && value == missing {
			file := tree.ParseName
			line := 1 + strings.Count(c.texts[file][:node.Position()], "\n")
			msg := fmt.Sprintf("Undefined value: '%s' referenced in %s at line %d", strings.Join(path, "."), file, line)
			if !c.reported[msg] {
				c.reported[msg] = true
				c.undefined = append(c.undefined, msg)
			}
		}
	}
}

// enter checks a named template the first time it is used.
func (c *undefinedChecker) enter(name string) {
	if tree := c.trees[name]; tree != nil && !c.entered[name] {
		c.entered[name] = true
		c.walk(tree, tree.Root)
	}
}

type missingValue struct{}

// missing marks a value that is not set, as opposed to one set to null.
var missing interface{} = &missingValue{}

// lookup returns the value at path, or missing. The second result is false if
// the value may come from a subchart's defaults.
func (c *undefinedChecker) lookup(path []string) (interface{}, bool) {
	var current interface{} = c.values
	for _, key := range path {
		m, _ := current.(map[string]interface{})
		value, exists := m[key]
		if !exists {
			return missing, !c.subcharts[path[0]]
		}
		current = value
	}
	return current, true
}

// eval returns the value of an expression, and whether it could be determined.
func (c *undefinedChecker) eval(node parse.Node) (interface{}, bool) {
	switch n := node.(type) {
	case *parse.PipeNode:
		var piped []parse.Node
		for i, cmd := range n.Cmds {
			args := append(append([]parse.Node{}, cmd.Args...), piped...)
			if i == len(n.Cmds)-1 {
				return c.call(args)
			}
			piped = []parse.Node{&parse.PipeNode{NodeType: parse.NodePipe, Cmds: []*parse.CommandNode{{NodeType: parse.NodeCommand, Args: args}}}}
		}
	case *parse.FieldNode, *parse.VariableNode:
		if path := valuesPath(node); len(path) > 0 {
			value, known := c.lookup(path)
			if value == missing {
				value = nil
			}
			return value, known
		}
	case *parse.StringNode:
		return n.Text, true
	case *parse.BoolNode:
		return n.True, true
	case *parse.NumberNode:
		if n.IsInt {
			return n.Int64, true
		}
		return n.Float64, n.IsFloat
	case *parse.NilNode:
		return nil, true
	}
	return nil, false
}

// call evaluates a command: a single value, or one of the common condition functions.
func (c *undefinedChecker) call(args []parse.Node) (interface{}, bool) {
	fn, ok := args[0].(*parse.IdentifierNode)
	if !ok {
		if len(args) != 1 {
			return nil, false
		}
		return c.eval(args[0])
	}

	if fn.Ident == "and" || fn.Ident == "or" {
		// One deciding argument settles the result, even if others are unknown.
		var last interface{}
		allKnown := true
		for _, arg := range args[1:] {
			value, known := c.eval(arg)
			if known && truthy(value) == (fn.Ident == "or") {
				return value, true
			}
			allKnown = allKnown && known
			last = value
		}
		return last, allKnown
	}

	values := make([]interface{}, 0, len(args)-1)
	for _, arg := range args[1:] {
		value, known := c.eval(arg)
		if !known {
			return nil, false
		}
		values = append(values, value)
	}
	switch {
	case (fn.Ident == "not" || fn.Ident == "empty") && len(values) == 1:
		return !truthy(values[0]), true
	case fn.Ident == "default" && len(values) == 2:
		if truthy(values[1]) {
			return values[1], true
		}
		return values[0], true
	case fn.Ident == "ne" && len(values) == 2:
		return fmt.Sprint(values[0]) != fmt.Sprint(values[1]), true
	case fn.Ident == "eq" && len(values) >= 2:
		for _, value := range values[1:] {
			if fmt.Sprint(values[0]) == fmt.Sprint(value) {
				return true, true
			}
		}
		return false, true
	}
	return nil, false
}

func truthy(value interface{}) bool {
	truth, _ := template.IsTrue(value)
	return truth
}

// funcName returns the function a command calls, or "".
func funcName(cmd *parse.CommandNode) string {
	if fn, ok := cmd.Args[0].(*parse.IdentifierNode); ok {
		return fn.Ident
	}
	return ""
}

// valuesPath returns the keys after `.Values` or `$.Values`, or nil.
func valuesPath(node parse.Node) []string {
	var ident []string
	switch n := node.(type) {
	case *parse.FieldNode:
		ident = n.Ident
	case *parse.VariableNode:
		if n.Ident[0] == "$" {
			ident = n.Ident[1:]
		}
	}
	if len(ident) < 2 || ident[0] != "Values" {
		return nil
	}
	return ident[1:]
}
