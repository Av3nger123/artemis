// Package expand turns a file that imports collections and uses their
// requests into a plain file: no import, no collection and no use,
// only scenarios whose steps are written out. Everything after it -- the
// checker, lowering, the runner -- sees a file it already understands.
//
// A copied token keeps the span it had where it was written, in the
// collection file, and is stamped with Via: one plus the index of the use
// that copied it in Result.Uses. Result.Chain says which use line brought a
// span in.
package expand

import (
	"slices"
	"sort"
	"strings"

	"artemis/pkg/dsl/ast"
	"artemis/pkg/dsl/diag"
	"artemis/pkg/dsl/parser"
	"artemis/pkg/dsl/token"
)

// Use is one expanded use line.
type Use struct {
	Span token.Span // the use line, in the scenario file
	Ref  string     // "orders.create", or "orders.create.no_stock" for a scenario
	Item token.Span // the name of the request or scenario it expanded; zero when it resolved to nothing
}

// Result is an expansion.
type Result struct {
	File    *ast.File         // only scenarios, vars, configs and steps
	Uses    []Use             // what Span.Via indexes (Via-1)
	Sources map[string]string // every file read, by name, for rendering diagnostics

	// Check is what the checker reads in place of File, or nil when that is
	// File. For a flow file it is the flow as one scenario, the flow's own
	// standalone check (FlowCheck): File holds no scenario, since a flow runs
	// only through a scenario file that names it.
	Check *ast.File
}

// Chain is the use lines that brought a span in, innermost first. A span
// written in place has none. A use written in a scenario is one; a step in a
// flow that calls an item is two, the step and then the scenario that ran
// the flow, because the step's own span was brought in by that scenario.
func (r *Result) Chain(s token.Span) []token.Span {
	var out []token.Span
	for via := s.Via; via > 0 && via <= len(r.Uses); {
		at := r.Uses[via-1].Span
		out = append(out, at)
		if at.Via >= via {
			break // a use is always entered after the one that brought it in
		}
		via = at.Via
	}
	return out
}

// expander holds one expansion: the files read, the collections they
// declare, and the use table being built.
type expander struct {
	l       Loader
	bag     *diag.Bag
	res     *Result
	loaded  map[string]*unit // by canonical name
	loading []string         // the import stack, for cycle messages
	owner   map[*ast.Collection]*unit
	literal map[*ast.StepDecl]bool // an expanded step whose body was written as an object literal

	standing map[*ast.Collection]standing // each collection's standalone check
	flows    map[*ast.Flow]standing       // each flow's standalone check
	silent   int                          // uses refused without a diagnostic of their own
}

// unit is one parsed file and the collections it can see by name.
type unit struct {
	name   string
	tree   *ast.File
	deps   []dep                      // the files this file imports directly
	own    []*ast.Collection          // collections declared in this file, in source order
	scope  map[string]*ast.Collection // the collection each import names, by that name
	byFile map[string]string          // the id each import with no as is in scope by, keyed by its file's name
	ok     bool                       // parsed without error
	lost   bool                       // an import failed, so a collection may be missing from scope
}

// dep is one import and the file it loaded.
type dep struct {
	imp  *ast.Import
	unit *unit
}

// Expand resolves tree's imports through l and replaces every use in its
// scenarios with the steps it stands for. l may be nil, for a file that was
// never on disk; an import is then an error.
//
// A file with no import, no collection and no use is returned as is -- the
// same pointer -- so a caller that never meets the feature sees no change.
func Expand(tree *ast.File, l Loader) (*Result, *diag.Bag) {
	return ExpandParsed(tree, l, true)
}

// ExpandParsed is Expand for a tree whose parse may have failed: parsed is
// false when the parser reported an error. A scenario file that did not parse
// does not load its flow, because what the flow would add to the parse error is
// noise -- and a flow found or not found depends on where the file is read
// from, which a parse error should not.
func ExpandParsed(tree *ast.File, l Loader, parsed bool) (*Result, *diag.Bag) {
	bag := diag.New()
	res := &Result{File: tree, Sources: map[string]string{}}
	if !needsExpansion(tree) {
		return res, bag
	}
	name := fileName(tree)
	e := &expander{
		l:       l,
		bag:     bag,
		res:     res,
		loaded:  map[string]*unit{},
		loading: []string{name},
		owner:   map[*ast.Collection]*unit{},
		literal: map[*ast.StepDecl]bool{},

		standing: map[*ast.Collection]standing{},
		flows:    map[*ast.Flow]standing{},
	}
	root := &unit{name: name, tree: tree, ok: parsed}
	e.imports(root)
	e.index(root)

	ref := flowRef(tree)
	out := &ast.File{EOF: tree.EOF}
	for _, d := range tree.Scenarios {
		switch v := d.(type) {
		case *ast.Flow:
			// A flow runs only through a scenario file that names it; on its
			// own it is checked, and the parser has reported a second one.
			if ref == nil && res.Check == nil {
				res.Check = e.flowFile(root, v)
			}
		case *ast.Import, *ast.Collection:
		case *ast.FlowRef:
			if v == ref {
				out.Scenarios = append(out.Scenarios, e.scenarios(root, v)...)
			}
		case *ast.Scenario:
			if ref != nil {
				continue // data for the flow; scenarios made a scenario of each
			}
			cp := *v
			cp.Body = e.body(root, v.Body)
			out.Scenarios = append(out.Scenarios, &cp)
		default:
			out.Scenarios = append(out.Scenarios, d)
		}
	}
	res.File = out

	// A diagnostic on a token a use copied in -- an override error on a
	// synthesised token -- names the use
	// lines that brought it in, like the checker's do in pkg/dsl/front.
	chained := diag.New()
	for _, d := range bag.All() {
		d.UsedFrom = res.Chain(d.Span)
		chained.Add(d)
	}
	return res, chained
}

// needsExpansion reports whether tree holds anything Expand rewrites.
func needsExpansion(tree *ast.File) bool {
	for _, d := range tree.Scenarios {
		switch v := d.(type) {
		case *ast.Import, *ast.Collection, *ast.Flow, *ast.FlowRef:
			return true
		case *ast.Scenario:
			if hasUse(v.Body) {
				return true
			}
		}
	}
	return false
}

// hasUse reports whether decls hold a use, at any depth of phase or block.
func hasUse(decls []ast.Decl) bool {
	for _, d := range decls {
		switch v := d.(type) {
		case *ast.UseDecl:
			return true
		case *ast.PhaseDecl:
			if hasUse(v.Body) {
				return true
			}
		case *ast.BlockDecl:
			for _, c := range v.Clauses {
				if hasUse(c.Body) {
					return true
				}
			}
		case *ast.Clause:
			if hasUse(v.Body) {
				return true
			}
		}
	}
	return false
}

// fileName is the name tree was parsed under.
func fileName(tree *ast.File) string {
	for _, t := range tree.Tokens(nil) {
		if t.Span.File != "" {
			return t.Span.File
		}
	}
	if tree.EOF.Span.File != "" {
		return tree.EOF.Span.File
	}
	return "main.art"
}

// body is a scenario body with each use replaced by its steps.
func (e *expander) body(u *unit, decls []ast.Decl) []ast.Decl {
	return e.bodyIn(u, decls, newScope(decls))
}

// bodyIn is body with the scenario's scope given, so a use inside setup or
// teardown is expanded knowing the scenario's vars, as one beside its steps is.
func (e *expander) bodyIn(u *unit, decls []ast.Decl, sc *scope) []ast.Decl {
	out := make([]ast.Decl, 0, len(decls))
	for _, d := range decls {
		if phase, ok := d.(*ast.PhaseDecl); ok {
			cp := *phase
			cp.Body = e.bodyIn(u, phase.Body, sc.below(out))
			out = append(out, &cp)
			continue
		}
		if flow, ok := d.(*ast.BlockDecl); ok {
			cp := *flow
			cp.Clauses = make([]*ast.Clause, len(flow.Clauses))
			for i, c := range flow.Clauses {
				cp.Clauses[i] = e.clauseIn(u, c, sc.below(out))
			}
			out = append(out, &cp)
			continue
		}
		if use, ok := d.(*ast.UseDecl); ok {
			out = append(out, e.expandUse(u, use, sc.below(out))...)
			continue
		}
		out = append(out, d)
	}
	return out
}

// clauseIn is a block's clause with each use in its body expanded -- and, for
// a switch, in each of its cases.
func (e *expander) clauseIn(u *unit, c *ast.Clause, sc *scope) *ast.Clause {
	cp := *c
	body := make([]ast.Decl, 0, len(c.Body))
	var plain []ast.Decl
	flush := func() {
		if len(plain) > 0 {
			body = append(body, e.bodyIn(u, plain, sc)...)
			plain = nil
		}
	}
	for _, d := range c.Body {
		if inner, ok := d.(*ast.Clause); ok {
			flush()
			body = append(body, e.clauseIn(u, inner, sc))
			continue
		}
		plain = append(plain, d)
	}
	flush()
	cp.Body = body
	return &cp
}

// imports loads every file u imports.
func (e *expander) imports(u *unit) {
	for _, d := range u.tree.Scenarios {
		imp, ok := d.(*ast.Import)
		if !ok {
			continue
		}
		if e.l == nil {
			u.lost = true
			e.bag.Error(imp.Span(), diag.ImportNeedsFile, "import needs a file on disk").
				Hintf("run the file with artemis run, which reads imports from disk")
			continue
		}
		if loaded := e.load(u.name, imp); loaded != nil {
			u.deps = append(u.deps, dep{imp: imp, unit: loaded})
		} else {
			u.lost = true
		}
	}
}

// load reads, parses and indexes the file imp names, and the files it
// imports in turn. A file imported twice is read once.
func (e *expander) load(from string, imp *ast.Import) *unit {
	name, src, err := e.l.Load(from, imp.Path.Value)
	if err != nil {
		e.bag.Error(imp.Path.Span, diag.ImportNotFound, "cannot read %s: %v", imp.Path.Value, err)
		return nil
	}
	if i := slices.Index(e.loading, name); i >= 0 {
		chain := append(slices.Clone(e.loading[i:]), name)
		e.bag.Error(imp.Path.Span, diag.ImportCycle, "import cycle: %s", strings.Join(chain, " -> "))
		return nil
	}
	if u, ok := e.loaded[name]; ok {
		return u
	}
	return e.loadSource(name, src)
}

// loadSource parses, indexes and records the file name holds, and the files
// it imports in turn.
func (e *expander) loadSource(name, src string) *unit {
	tree, pb := e.parse(name, src)
	e.bag.Merge(pb)
	e.res.Sources[name] = src
	u := &unit{name: name, tree: tree, ok: !pb.HasErrors()}
	e.loaded[name] = u

	e.loading = append(e.loading, name)
	e.imports(u)
	e.loading = e.loading[:len(e.loading)-1]
	e.index(u)
	return u
}

// parse is the tree of the file name, read from src.
func (e *expander) parse(name, src string) (*ast.File, *diag.Bag) {
	return parser.Parse(name, src)
}

// index checks u's shape (shape.go), then fills u's own collections and its
// scope: the collection of each file it imports directly, by the import's
// `as` or else by the file's name (parser.ImportName). A collection's own
// name is a title, and no use reads it. Imports are not transitive. Then it
// checks each of u's own collections on its own; an imported one was checked
// when its file was indexed.
func (e *expander) index(u *unit) {
	e.checkShape(u)
	for _, d := range u.tree.Scenarios {
		if c, ok := d.(*ast.Collection); ok {
			u.own = append(u.own, c)
			e.owner[c] = u
		}
	}
	u.scope = map[string]*ast.Collection{}
	u.byFile = map[string]string{}
	named := map[string]*ast.Import{}
	for _, d := range u.deps {
		if len(d.unit.own) == 0 {
			u.lost = true
			// A file that did not parse has said why already.
			if d.unit.ok {
				e.bag.Error(d.imp.Path.Span, diag.ImportNoCollection, "%s holds no collection to use", d.imp.Path.Value).
					Hintf("import a collection file: a scenario file is run, never imported")
			}
			continue
		}
		name, at := d.imp.Name.Value, d.imp.Name.Span
		if d.imp.Name.Text == "" {
			// With no as, the collection is in scope by its id. An old
			// collection, titled in quotes, is by its file's name.
			at = d.imp.Path.Span
			if id := d.unit.own[0].Name; id.Kind == token.Ident {
				name = id.Value
				if stem, ok := parser.ImportName(d.imp.Path.Value); ok && stem != name {
					u.byFile[stem] = name
				}
			} else {
				var ok bool
				name, ok = parser.ImportName(d.imp.Path.Value)
				if !ok {
					u.lost = true
					e.bag.Error(at, diag.ImportNeedsName, "a use reads an import by its file's name, and %q cannot be one", name).
						Hintf("name it: import %s as %s", d.imp.Path.Text, parser.IdentLike(name))
					continue
				}
			}
		}
		if prev, dup := named[name]; dup {
			e.bag.Error(at, diag.DuplicateImportName, "two imports are named %s", name).
				Hintf("the first is on line %d; name one of them another way with as", prev.Span().Line)
			continue
		}
		named[name] = d.imp
		u.scope[name] = d.unit.own[0]
	}
	for _, c := range u.own {
		e.checkCollection(u, c)
	}
}

// resolve finds the collection and request a use names.
func (e *expander) resolve(u *unit, use *ast.UseDecl) (coll *ast.Collection, item ast.Decl, ok bool) {
	if use.Collection.Text != "" {
		name := use.Collection.Value
		coll = u.scope[name]
		if coll == nil {
			if u.lost {
				// The failed import has been reported, and is most likely
				// where the collection was.
				e.silent++
				return nil, nil, false
			}
			r := e.bag.Error(use.Collection.Span, diag.UnknownCollection, "no collection %q is in scope here", name)
			if id, ok := u.byFile[name]; ok {
				r.Hintf("an import with no as is in scope by its collection's id: write %s.%s", id, use.Item.Value)
			} else if !r.DidYouMean(name, keys(u.scope)) {
				r.Hintf("import the file that declares it")
			}
			return nil, nil, false
		}
	} else {
		e.bag.Error(use.Item.Span, diag.UnknownItem,
			"a use names a collection's request: write <collection>.%s", use.Item.Value)
		return nil, nil, false
	}
	owner := e.owner[coll]
	if owner == nil || !owner.ok || !e.checkCollection(owner, coll) {
		// Its own errors have been reported once, where it is written.
		e.silent++
		return nil, nil, false
	}
	var names []string
	for _, d := range coll.Items {
		n := itemName(d)
		if n == "" {
			continue
		}
		if n == use.Item.Value {
			return coll, d, true
		}
		names = append(names, n)
	}
	r := e.bag.Error(use.Item.Span, diag.UnknownItem, "%s has no request %q", use.Collection.Value, use.Item.Value)
	if !r.DidYouMean(use.Item.Value, names) && len(names) > 0 {
		r.Hintf("%s has %s", use.Collection.Value, strings.Join(names, ", "))
	}
	return nil, nil, false
}

// itemScenario finds the scenario of r a use names: nil when it names none, and
// false, reported, when r does not have it.
func (e *expander) itemScenario(use *ast.UseDecl, r *ast.RequestDecl) (*ast.ItemScenario, bool) {
	if use.Scenario.Text == "" {
		return nil, true
	}
	var names []string
	for _, d := range r.Scenarios {
		s, ok := d.(*ast.ItemScenario)
		if !ok {
			continue
		}
		if s.Name.Value == use.Scenario.Value {
			return s, true
		}
		names = append(names, s.Name.Value)
	}
	item := use.Collection.Value + "." + use.Item.Value
	ref := e.bag.Error(use.Scenario.Span, diag.UnknownItem, "%s has no scenario %q", item, use.Scenario.Value)
	if len(names) == 0 {
		ref.Hintf("%s has no scenarios; call it as %s", item, item)
	} else if !ref.DidYouMean(use.Scenario.Value, names) {
		ref.Hintf("%s has %s", item, strings.Join(names, ", "))
	}
	return nil, false
}

// itemName is a request's name, "" for anything else.
func itemName(d ast.Decl) string {
	if r, ok := d.(*ast.RequestDecl); ok {
		return r.Name.Value
	}
	return ""
}

// itemSpan is the span of d's name, where a reader goes to find it.
func itemSpan(d ast.Decl) token.Span {
	if r, ok := d.(*ast.RequestDecl); ok {
		return r.Name.Span
	}
	return token.Span{}
}

func keys(m map[string]*ast.Collection) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// expandUse returns the step one use stands for: its request written out,
// the lines of the scenario the use names applied, its parameters bound to the
// use's arguments, then the use's override lines applied, then `as` renaming the step's captures. u is the scenario's file,
// and sc the context the use reads a missing input from.
func (e *expander) expandUse(u *unit, use *ast.UseDecl, sc *scope) []ast.Decl {
	e.res.Uses = append(e.res.Uses, Use{Span: use.Span(), Ref: use.Ref()})
	via := len(e.res.Uses)

	_, item, ok := e.resolve(u, use)
	if !ok {
		return nil
	}
	e.res.Uses[via-1].Item = itemSpan(item)
	stamp := stampVia(via)

	switch it := item.(type) {
	case *ast.RequestDecl:
		scen, ok := e.itemScenario(use, it)
		if !ok {
			return nil
		}
		if scen != nil {
			e.res.Uses[via-1].Item = scen.Name.Span
		}
		env, ok := e.bind(use, it, scen, inputs(it), sc, stamp)
		if !ok {
			return nil
		}
		s := e.requestStep(it, scen, stepName(use), env, via)
		if use.Label.Text != "" {
			// The call's own label wins over the scenario's and the item's.
			s.LabelAs, s.Label = use.LabelAs, use.Label
		}
		e.override(via, s, use.Lines)
		if use.Alias.Text != "" {
			e.renameCaptures([]*ast.StepDecl{s}, use.Alias.Value, via)
		}
		return []ast.Decl{s}
	}
	return nil
}

// requestStep is r written out as a step called name, brought in by use via,
// with its parameters replaced by their values at this use. name is a token of
// no span: its kind says how `artemis expand` prints it. The step takes scen's
// label, else r's, and a call with a label of its own puts it in place after.
//
// scen, when it is not nil, is the scenario of r the use names. Its lines are
// applied before the parameters are replaced, because they read them too.
func (e *expander) requestStep(r *ast.RequestDecl, scen *ast.ItemScenario, name token.Token, env map[string]ast.Expr, via int) *ast.StepDecl {
	stamp := stampVia(via)
	cl := ast.Clone(r, stamp)
	name.Span = cl.Name.Span
	s := &ast.StepDecl{
		Keyword: synth(token.Ident, "step", "step", cl.Keyword.Span),
		Name:    name,
		LabelAs: cl.LabelAs,
		Label:   cl.Label,
		LBrace:  cl.LBrace,
		Action:  cl.Action,
		Body:    cl.Body,
		RBrace:  cl.RBrace,
	}
	e.writtenLiteral(s, s.Action)
	if scen != nil {
		sc := ast.Clone(scen, stamp)
		if sc.Label.Text != "" {
			s.LabelAs, s.Label = sc.LabelAs, sc.Label
		}
		e.apply(via, s, sc.Lines)
	}
	substStep(s, env)
	return s
}

// stepName is the name of the step use expands to: the call's id as it was
// written -- an identifier, or a quoted name in the old form -- or, for an
// old use with no name, its alias or its reference, in quotes.
func stepName(use *ast.UseDecl) token.Token {
	name := prefix(use)
	if use.Name.Kind == token.Ident {
		return synth(token.Ident, name, name, token.Span{})
	}
	return synth(token.String, quote(name), name, token.Span{})
}

// synth is a token that was never written, placed at at so a diagnostic on it
// still points somewhere real.
func synth(kind token.Kind, text, value string, at token.Span) token.Token {
	return token.Token{Kind: kind, Text: text, Value: value, Span: at}
}

// quote is name as a string literal's source: the escapes the lexer reads
// back, so a row's text -- which may hold a quote, a dollar or a newline --
// round-trips through `artemis expand`.
func quote(name string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return `"` + r.Replace(name) + `"`
}

// stampVia marks a copied token as brought in by use number via.
func stampVia(via int) func(token.Token) token.Token {
	return func(t token.Token) token.Token {
		if !t.Span.IsZero() && t.Span.Via == 0 {
			t.Span.Via = via
		}
		return t
	}
}

func identity(t token.Token) token.Token { return t }
