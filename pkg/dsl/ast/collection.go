package ast

import "artemis/pkg/dsl/token"

// Import is `import "collections/auth.art"` or `import "Backend APIs.art" as
// api`: the name a use reads the file's collection by, which is the file's
// own name when it has no `as`. It sits in File.Scenarios with the scenarios
// and collections, because that slice is the file's top level and is what
// keeps Source exact.
type Import struct {
	Keyword token.Token // import
	Path    token.Token // the String
	As      token.Token // zero when absent
	Name    token.Token // the Ident after as; zero when absent
}

func (i *Import) Tokens(dst []token.Token) []token.Token {
	return appendTok(appendTok(appendTok(appendTok(dst, i.Keyword), i.Path), i.As), i.Name)
}
func (i *Import) Span() token.Span { return spanOf(i) }
func (i *Import) decl()            {}

// Collection is `collection "Orders API" { request ... }`: single requests,
// each one action. Its name is a title, any text: a use reads the collection
// by the name its file is imported as.
type Collection struct {
	Keyword token.Token
	Name    token.Token
	LabelAs token.Token // "as" before the label; zero when absent
	Label   token.Token // the String after as: the label people read; zero when absent
	LBrace  token.Token
	Items   []Decl // *RequestDecl or *Bad
	RBrace  token.Token
}

func (c *Collection) Tokens(dst []token.Token) []token.Token {
	dst = appendTok(dst, c.Keyword)
	dst = appendTok(dst, c.Name)
	dst = appendTok(dst, c.LabelAs)
	dst = appendTok(dst, c.Label)
	dst = appendTok(dst, c.LBrace)
	for _, d := range c.Items {
		dst = appendNode(dst, d)
	}
	return appendTok(dst, c.RBrace)
}
func (c *Collection) Span() token.Span { return spanOf(c) }
func (c *Collection) decl()            {}

// Param is one parameter: `sku`, `qty = 1`, or `secret password`.
type Param struct {
	Secret  token.Token // zero when absent
	Name    token.Token
	Assign  token.Token // zero when there is no default
	Default Expr        // nil when required
	Comma   token.Token
}

func (p *Param) Tokens(dst []token.Token) []token.Token {
	dst = appendTok(dst, p.Secret)
	dst = appendTok(dst, p.Name)
	dst = appendTok(dst, p.Assign)
	dst = appendNode(dst, p.Default)
	return appendTok(dst, p.Comma)
}
func (p *Param) Span() token.Span { return spanOf(p) }

// Params is the parenthesised parameter list of a request.
type Params struct {
	LParen token.Token
	List   []*Param
	RParen token.Token
}

func (p *Params) Tokens(dst []token.Token) []token.Token {
	dst = appendTok(dst, p.LParen)
	for _, x := range p.List {
		dst = appendNode(dst, x)
	}
	return appendTok(dst, p.RParen)
}
func (p *Params) Span() token.Span { return spanOf(p) }

// RequestDecl is `request create(sku, qty = 1) { <action> <stmt>... }`: the
// body of a step, with parameters and without a quoted name.
type RequestDecl struct {
	Keyword token.Token // request, command or query
	Name    token.Token
	LabelAs token.Token // "as" before the label; zero when absent
	Label   token.Token // the String after as: the label people read; zero when absent
	Params  *Params     // nil for an item whose inputs are vars
	LBrace  token.Token
	Inputs  []*VarDecl // the var lines above the action: the item's inputs
	Action  Action
	Body    []Stmt

	// Scenarios are the item's named variations, written after its own lines:
	// *ItemScenario, or *Bad for a line that did not parse or came too late.
	Scenarios []Decl
	RBrace    token.Token
}

func (r *RequestDecl) Tokens(dst []token.Token) []token.Token {
	dst = appendTok(dst, r.Keyword)
	dst = appendTok(dst, r.Name)
	dst = appendTok(dst, r.LabelAs)
	dst = appendTok(dst, r.Label)
	dst = appendNode(dst, r.Params)
	dst = appendTok(dst, r.LBrace)
	for _, in := range r.Inputs {
		dst = appendNode(dst, in)
	}
	for _, it := range r.items() {
		dst = appendNode(dst, it)
	}
	for _, s := range r.Scenarios {
		dst = appendNode(dst, s)
	}
	return appendTok(dst, r.RBrace)
}

// items is the action and statements in source order, as StepDecl.items.
func (r *RequestDecl) items() []Node {
	return (&StepDecl{Action: r.Action, Body: r.Body}).items()
}

// Type is the step type the item's keyword names: "api" for request,
// "terminal" for command and "db" for query.
func (r *RequestDecl) Type() string {
	switch r.Keyword.Value {
	case "command":
		return "terminal"
	case "query":
		return "db"
	}
	return "api"
}

func (r *RequestDecl) Span() token.Span { return spanOf(r) }
func (r *RequestDecl) decl()            {}

// ItemScenario is `scenario text_file as "Upload a text file" { ... }` in a
// collection's item: a variation of it, written as the lines a step that calls
// the item may hold, and `var` lines for outputs of its own.
type ItemScenario struct {
	Keyword token.Token // scenario
	Name    token.Token
	LabelAs token.Token // "as" before the label; zero when absent
	Label   token.Token // the String after as; zero when absent
	LBrace  token.Token
	Lines   []Stmt // *Field, *BodySet, *Drop, *Expect, *Capture, *Bad
	RBrace  token.Token
}

func (s *ItemScenario) Tokens(dst []token.Token) []token.Token {
	dst = appendTok(dst, s.Keyword)
	dst = appendTok(dst, s.Name)
	dst = appendTok(dst, s.LabelAs)
	dst = appendTok(dst, s.Label)
	dst = appendTok(dst, s.LBrace)
	for _, l := range s.Lines {
		dst = appendNode(dst, l)
	}
	return appendTok(dst, s.RBrace)
}
func (s *ItemScenario) Span() token.Span { return spanOf(s) }
func (s *ItemScenario) decl()            {}

// UseDecl is `use auth.login as admin { user = "alice" ... }`. It is legal in
// a scenario body, and pkg/dsl/expand replaces it with the step it names
// before the checker sees the file.
//
// `step "log in" = auth.login { ... }` is the same node: Step, Name and Assign
// are set and Keyword is zero.
type UseDecl struct {
	Step       token.Token // step; zero for the use form
	Name       token.Token // the Ident (or, old form, String) naming the step; zero for the use form
	LabelAs    token.Token // "as" before the label; zero when absent
	Label      token.Token // the String after as; zero when absent
	Assign     token.Token // =; zero for the use form
	Keyword    token.Token // use; zero for the step form
	Collection token.Token // zero for a bare sibling ref
	Dot        token.Token // zero for a bare sibling ref
	Item       token.Token
	// ScenarioDot and Scenario are the `.text_file` naming one of the item's
	// scenarios; both zero for the plain item.
	ScenarioDot token.Token
	Scenario    token.Token
	As          token.Token // zero when absent
	Alias       token.Token // zero when absent
	LBrace      token.Token // zero when there is no block
	Lines       []Stmt      // *Field, *BodySet, *Drop, *Expect, *Bad
	RBrace      token.Token
}

func (u *UseDecl) Tokens(dst []token.Token) []token.Token {
	dst = appendTok(dst, u.Step)
	dst = appendTok(dst, u.Name)
	dst = appendTok(dst, u.LabelAs)
	dst = appendTok(dst, u.Label)
	dst = appendTok(dst, u.Assign)
	dst = appendTok(dst, u.Keyword)
	dst = appendTok(dst, u.Collection)
	dst = appendTok(dst, u.Dot)
	dst = appendTok(dst, u.Item)
	dst = appendTok(dst, u.ScenarioDot)
	dst = appendTok(dst, u.Scenario)
	dst = appendTok(dst, u.As)
	dst = appendTok(dst, u.Alias)
	dst = appendTok(dst, u.LBrace)
	for _, l := range u.Lines {
		dst = appendNode(dst, l)
	}
	return appendTok(dst, u.RBrace)
}
func (u *UseDecl) Span() token.Span { return spanOf(u) }
func (u *UseDecl) decl()            {}

// StepName is the name the expanded step takes: the step form's Name, or the
// reference for the use form.
func (u *UseDecl) StepName() string {
	if u.Name.Text != "" {
		return u.Name.Value
	}
	return u.Ref()
}

// Ref is the reference as written: "auth.login", "docs.upload.text_file" for
// an item's scenario, or "create" for a sibling.
func (u *UseDecl) Ref() string {
	ref := u.Item.Value
	if u.Collection.Text != "" {
		ref = u.Collection.Value + "." + ref
	}
	if u.Scenario.Text != "" {
		ref += "." + u.Scenario.Value
	}
	return ref
}

// PathPart is one `.name` of a BodySet path.
type PathPart struct{ Dot, Name token.Token }

// BodySet is `body.qty = 5` in a use block: set one field of a literal body.
type BodySet struct {
	Body   token.Token
	Path   []PathPart
	Assign token.Token
	Value  Expr
	Comma  token.Token
}

func (b *BodySet) Tokens(dst []token.Token) []token.Token {
	dst = appendTok(dst, b.Body)
	for _, p := range b.Path {
		dst = appendTok(appendTok(dst, p.Dot), p.Name)
	}
	dst = appendTok(dst, b.Assign)
	dst = appendNode(dst, b.Value)
	return appendTok(dst, b.Comma)
}
func (b *BodySet) Span() token.Span { return spanOf(b) }
func (b *BodySet) stmt()            {}

// Keys is the path as names: body.a.b -> ["a", "b"].
func (b *BodySet) Keys() []string {
	out := make([]string, len(b.Path))
	for i, p := range b.Path {
		out[i] = p.Name.Value
	}
	return out
}

// Drop is `drop expects`.
type Drop struct{ Keyword, What, Comma token.Token }

func (d *Drop) Tokens(dst []token.Token) []token.Token {
	return appendTok(appendTok(appendTok(dst, d.Keyword), d.What), d.Comma)
}
func (d *Drop) Span() token.Span { return spanOf(d) }
func (d *Drop) stmt()            {}
