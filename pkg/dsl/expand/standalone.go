package expand

import (
	"fmt"
	"slices"

	"artemis/pkg/dsl/ast"
	"artemis/pkg/dsl/check"
	"artemis/pkg/dsl/diag"
	"artemis/pkg/dsl/token"
)

// A collection's standing: whether its standalone check has run, and how it
// went. The zero value is unchecked.
type standing uint8

const (
	unchecked standing = iota
	checking           // its check is running
	sound              // checked without error
	broken             // checked with an error, which has been reported; never expanded
)

// checkCollection checks every item of c on its own, once: each becomes a
// synthetic scenario that goes through check.Check, and the checker's
// diagnostics are reported against the collection file. It reports whether c
// is sound; a broken collection is never expanded, so its errors are not
// reported again per use.
//
// A collection is checked when its file is indexed.
func (e *expander) checkCollection(u *unit, c *ast.Collection) bool {
	switch e.standing[c] {
	case sound, checking:
		return true
	case broken:
		return false
	}
	if !u.ok {
		// The parser has reported it; checking what it recovered would only
		// cascade. resolve already refuses a use of it.
		e.standing[c] = broken
		return false
	}
	e.standing[c] = checking
	for _, d := range c.Items {
		it, ok := d.(*ast.RequestDecl)
		if !ok {
			continue
		}
		if !e.checkItem(c, it, nil) {
			// Its scenarios would only repeat the same error.
			e.standing[c] = broken
			continue
		}
		for _, s := range it.Scenarios {
			if s, ok := s.(*ast.ItemScenario); ok && !e.checkItem(c, it, s) {
				e.standing[c] = broken
			}
		}
	}
	if e.standing[c] == checking {
		e.standing[c] = sound
	}
	return e.standing[c] == sound
}

// checkItem checks one request of c, as the scenario scen of it when that is
// not nil, and reports whether it is sound. The
// use table and the bag are scratch here: the step built is thrown away, and
// the checker's diagnostics are reported with no Via, pointing at the
// collection as written, not at a use.
func (e *expander) checkItem(c *ast.Collection, it *ast.RequestDecl, scen *ast.ItemScenario) bool {
	ref := c.Name.Value + "." + it.Name.Value

	uses, bag, silent := e.res.Uses, e.bag, e.silent
	e.res.Uses, e.bag = nil, diag.New()
	defer func() { e.res.Uses = uses }()

	list := inputs(it)
	e.rootCaptures(it.Body)
	if scen != nil {
		e.rootCaptures(scen.Lines)
		set, _ := e.passed(ref+"."+scen.Name.Value, it, list, scen.Lines)
		for i, in := range list {
			if f := set[in.Name.Value]; f != nil {
				list[i].Default = f.Value
			}
		}
	}
	vars := paramVars(list)
	steps := []ast.Decl{e.requestStep(it, scen, synth(token.Ident, it.Name.Value, it.Name.Value, token.Span{}), nil, 0)}

	ok := !e.bag.HasErrors() && e.silent == silent
	if ok {
		body := append(vars, steps...)
		file := &ast.File{Scenarios: []ast.Decl{&ast.Scenario{
			Keyword: synth(token.Ident, "scenario", "scenario", token.Span{}),
			Name:    synth(token.String, quote(ref), ref, token.Span{}),
			Body:    body,
		}}}
		_, cb := check.Check(file)
		e.bag.Merge(cb)
		ok = !e.bag.HasErrors()
	}

	scratch := e.bag
	e.bag, e.silent = bag, silent
	for _, d := range scratch.All() {
		d.Span.Via = 0
		if below := slices.IndexFunc(list, func(in input) bool {
			return d.Code == diag.UnknownIdentifier && d.Message == fmt.Sprintf("unknown name %q", in.Name.Value)
		}); below >= 0 {
			d.Hint = list[below].Name.Value + " is an input too, but an input's value reads only the inputs declared above it"
			e.bag.Add(d)
			continue
		}
		if d.Code == diag.UnknownIdentifier && len(d.Suggestions) == 0 {
			// Not a near miss: a name the scenario would have to supply,
			// which a collection only ever takes as an input.
			add := "add it as a parameter of " + ref
			if it.Params == nil {
				add = "add it as an input of " + ref + ": a var above the action"
			}
			d.Hint = add + "\n" + d.Hint
		}
		e.bag.Add(d)
	}
	return ok
}

// paramVars is a var for each input, parameter or var, in order: its default
// as its value, or null for a required one. Each is
// placed at the input's name, so a diagnostic on it points at the input.
func paramVars(list []input) []ast.Decl {
	if len(list) == 0 {
		return nil
	}
	out := make([]ast.Decl, 0, len(list))
	for _, p := range list {
		at := p.Name.Span
		var value ast.Expr = &ast.Literal{Tok: synth(token.Null, "null", "", at)}
		if !isNil(p.Default) {
			value = ast.Clone(p.Default, identity)
		}
		out = append(out, &ast.VarDecl{
			Keyword: synth(token.Ident, "var", "var", at),
			Name:    p.Name,
			Assign:  synth(token.Assign, "=", "", at),
			Value:   value,
		})
	}
	return out
}

// observationRoots is every step type's observation roots: body, status,
// stdout, page and the rest.
var observationRoots = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range check.StepTypes() {
		for _, r := range check.Roots(t) {
			m[r] = true
		}
	}
	return m
}()

// rootCaptures reports every capture body writes that is named after an
// observation root. `as` renames a use's captures and every template read of
// them, and a later step's read of the root itself is one: under `as z`,
// `capture body = ...` then `expect body.y == 1` would read z_body.y.
func (e *expander) rootCaptures(body []ast.Stmt) {
	for _, st := range body {
		c, ok := st.(*ast.Capture)
		if !ok || !observationRoots[c.Name.Value] {
			continue
		}
		e.bag.Error(c.Name.Span, diag.RootCapture, "an item may not write %q: it names a step's observation", c.Name.Value).
			Hintf("rename it, e.g. %s_value; a later step's `%s` would be ambiguous", c.Name.Value, c.Name.Value)
	}
}
