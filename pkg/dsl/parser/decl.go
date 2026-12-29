package parser

import (
	"strings"

	"artemis/pkg/dsl/ast"
	"artemis/pkg/dsl/diag"
	"artemis/pkg/dsl/token"
)

// parseFile is `File = { Import } { Collection | Scenario }`, or a flow file
// or a scenario file, which flowfile.go reads.
//
// An empty file is valid and yields a File with no scenarios. Anything at the
// top level that is none of the three is reported once and recovered past, so
// a stray line above a scenario does not cost the scenario. An import below a
// collection or a scenario still parses, and is reported where it stands.
func (p *parser) parseFile() *ast.File {
	file := &ast.File{}
	seenBody := false

	for !p.at(token.EOF) {
		before := p.i

		switch {
		case p.atWord("import"):
			imp := p.parseImport()
			if seenBody {
				p.errorf(tokenAt(imp), diag.ImportPlacement,
					"an import must come before every collection and scenario").
					Hintf("move it to the top of the file")
			}
			file.Scenarios = append(file.Scenarios, imp)
		case p.atWord("collection"):
			seenBody = true
			file.Scenarios = append(file.Scenarios, p.parseCollection())
		case p.atWord("flow"):
			seenBody = true
			file.Scenarios = append(file.Scenarios, p.parseFlowHead(len(file.Scenarios) == 0))
		case p.atWord("scenario") && p.scenarioFile:
			seenBody = true
			file.Scenarios = append(file.Scenarios, p.parseDataScenario())
		case p.atWord("scenario"):
			seenBody = true
			file.Scenarios = append(file.Scenarios, p.parseScenario())
		case p.atWord("suite") && p.peekKindAt(1, token.LBrace):
			seenBody = true
			file.Scenarios = append(file.Scenarios, p.parseSuite())
		default:
			p.errorf(p.peek(), diag.UnexpectedToken,
				"expected \"import\", \"collection\" or \"scenario\", found %s", describe(p.peek())).
				Hintf("a file holds imports, then collections and scenarios")
			file.Scenarios = append(file.Scenarios, p.recoverTo())
		}

		// recoverTo always consumes a token when there is one, and
		// parseScenario consumes its keyword, so this cannot spin -- but the
		// loop asserts it rather than trusting it, because a hang is as much
		// a fuzz failure as a panic.
		if p.i == before {
			file.Scenarios = append(file.Scenarios, &ast.Bad{Toks: []token.Token{p.consumeRaw()}})
		}
	}

	p.flowFileHolds(file)
	file.EOF = p.peek()
	return file
}

// parseScenario is `scenario "name" { { ConfigDecl | VarDecl | StepDecl } }`.
func (p *parser) parseScenario() ast.Decl {
	s := &ast.Scenario{Keyword: p.next()}

	// A data-driven scenario's name may interpolate its row, so an
	// interpolated string is a name here -- but only with a for clause, which
	// is checked once the clause has had its chance to appear.
	templated := p.at(token.StringStart)
	if templated {
		s.Name = template(p.parseInterp().Tokens(nil))
	} else {
		name, ok := p.expectIdentOrString("a scenario id, like full_price")
		if !ok {
			return p.badFrom(s.Keyword)
		}
		s.Name = name
	}
	s.LabelAs, s.Label = p.parseLabel()

	if p.atWord("for") {
		s.For = p.parseFor()
	}
	if templated && s.For == nil {
		p.errorf(s.Name, diag.UnexpectedToken,
			"a scenario name can interpolate only a row of data, and this scenario has no for clause").
			Hintf(`scenario "login as ${user.role}" for user in json("users.json") { ... }`)
	}

	open, ok := p.expect(token.LBrace, "\"{\" to open the scenario")
	if !ok {
		consumed := []token.Token{s.Keyword, s.Name, s.LabelAs, s.Label}
		if s.For != nil {
			consumed = s.For.Tokens(consumed)
		}
		return p.badFrom(consumed...)
	}
	s.LBrace = open

	s.Body, s.RBrace = p.parseScenarioBody(open)
	return s
}

// parseFor is `for [secret] <name> in <expr>`, the clause that makes a scenario
// one per row of data. What the expression may be -- a value known before the
// run -- is pkg/dsl/expand's to judge, where the rows are made.
func (p *parser) parseFor() *ast.ForClause {
	f := &ast.ForClause{Keyword: p.next()}
	if p.atWord("secret") {
		f.Secret = p.next()
	}
	if !p.at(token.Ident) {
		p.errorf(p.peek(), diag.UnexpectedToken,
			"expected the name each row is bound to after \"for\", found %s", describe(p.peek())).
			Hintf(`for user in json("users.json")`)
		return f
	}
	f.Var = p.next()
	if !p.atWord("in") {
		p.errorf(p.peek(), diag.UnexpectedToken,
			"expected \"in\" after \"for %s\", found %s", f.Var.Value, describe(p.peek())).
			Hintf(`for %s in json("rows.json")`, f.Var.Value)
		return f
	}
	f.In = p.next()
	f.Source = p.parseExpr()
	return f
}

// template is an interpolated scenario name as one String token: the source
// exactly as written, delimiters and all, with the trivia either side of it
// kept on the token rather than in its text. Its Value is the template between
// the quotes, which pkg/dsl/expand parses once per row.
func template(toks []token.Token) token.Token {
	t := fuse(toks)
	last := toks[len(toks)-1]
	var trail strings.Builder
	token.WriteTrivia(&trail, last.Trailing)
	t.Text = strings.TrimSuffix(t.Text, trail.String())
	t.Trailing = last.Trailing
	t.Kind, t.Code, t.Message = token.String, "", ""
	if len(t.Text) >= 2 {
		t.Value = t.Text[1 : len(t.Text)-1]
	}
	return t
}

// parseSuite is `suite { ... }`: a folder's setup, teardown and vars, shared by
// every scenario below it. It is a Scenario whose keyword is `suite` and which
// has no name -- it is named by its folder -- so it is expanded, checked and
// lowered by everything a scenario is, setup and teardown included.
func (p *parser) parseSuite() ast.Decl {
	s := &ast.Scenario{Keyword: p.next()}
	s.LBrace = p.next() // the caller saw it
	s.Body, s.RBrace = p.parseScenarioBody(s.LBrace)
	return s
}

// parseScenarioBody reads declarations until the closing brace.
func (p *parser) parseScenarioBody(open token.Token) ([]ast.Decl, token.Token) {
	var body []ast.Decl

	for !p.at(token.RBrace) && !p.at(token.EOF) {
		before := p.i
		body = append(body, p.parseScenarioDecl())
		if p.i == before {
			body = append(body, &ast.Bad{Toks: []token.Token{p.consumeRaw()}})
		}
	}

	if p.at(token.EOF) {
		p.unclosed(open, "scenario")
		return body, token.Token{}
	}
	return body, p.next()
}

// parseScenarioDecl is one of the four declarations a scenario body holds.
func (p *parser) parseScenarioDecl() ast.Decl {
	switch {
	case p.atWord("config"):
		return p.parseConfig()
	case p.atWord("var"), p.atWord("secret") && p.peekWordAt(1, "var"),
		p.atWord("private") && p.peekWordAt(1, "var"):
		return p.parseVar()
	case p.atWord("step"):
		return p.parseStep()
	case p.atWord("use"):
		return p.parseUse()
	case p.atWord("setup"), p.atWord("teardown"):
		return p.parsePhase()
	case p.atBlock():
		return p.parseBlockDecl()
	case p.atWord("tags") && p.peekKindAt(1, token.Assign):
		d := &ast.TagsDecl{Keyword: p.next(), Assign: p.next()}
		d.Value = p.parseExpr()
		return d
	}

	// `secret` before a word it cannot modify gets its own message. Falling
	// through would suggest "config", "var", "step" or "use" in place of `secret`
	// itself, which is not what the author got wrong.
	if p.atWord("secret") {
		at := p.next()
		p.errorf(p.peek(), diag.UnexpectedToken,
			"expected \"var\" or \"capture\" after \"secret\", found %s", describe(p.peek())).
			DidYouMean(p.peek().Value, []string{"var", "capture"})
		return p.badFrom(at)
	}

	p.errorf(p.peek(), diag.UnexpectedToken,
		"expected \"config\", \"var\", \"step\", \"use\", \"setup\", \"teardown\" or a block, found %s", describe(p.peek())).
		DidYouMean(p.peek().Value, append([]string{"config", "var", "step", "use", "setup", "teardown"}, flowWords...))
	return p.recoverTo()
}

// parsePhase is `setup { ... }` or `teardown { ... }`: the steps and use lines
// that run before the scenario's own steps, or after them.
func (p *parser) parsePhase() ast.Decl {
	d := &ast.PhaseDecl{Keyword: p.next()}
	open, ok := p.expect(token.LBrace, `"{" to open `+d.Keyword.Value)
	if !ok {
		return p.badFrom(d.Keyword)
	}
	d.LBrace = open
	for !p.at(token.RBrace) && !p.at(token.EOF) {
		before := p.i
		switch {
		case p.atWord("step"):
			d.Body = append(d.Body, p.parseStep())
		case p.atWord("use"):
			d.Body = append(d.Body, p.parseUse())
		case p.atBlock():
			d.Body = append(d.Body, p.parseBlockDecl())
		default:
			p.errorf(p.peek(), diag.UnexpectedToken,
				"expected \"step\" or \"use\" in %s, found %s", d.Keyword.Value, describe(p.peek())).
				Hintf("a %s block holds steps; a var belongs to the scenario", d.Keyword.Value)
			d.Body = append(d.Body, p.recoverTo())
		}
		if p.i == before {
			d.Body = append(d.Body, &ast.Bad{Toks: []token.Token{p.consumeRaw()}})
		}
	}
	if p.at(token.EOF) {
		p.unclosed(open, d.Keyword.Value)
		return d
	}
	d.RBrace = p.next()
	return d
}

// parseConfig is `config <ident> { Setting... }`.
//
// The subject is any identifier, not just `browser`: the checker rejects the
// rest by name, with a did-you-mean, where a syntax error here would have
// nothing to suggest.
func (p *parser) parseConfig() ast.Decl {
	c := &ast.ConfigDecl{Keyword: p.next()}

	subject, ok := p.expectIdent("what to configure, like \"browser\"")
	if !ok {
		return p.badFrom(c.Keyword)
	}
	c.Subject = subject

	if !p.at(token.LBrace) {
		p.errorf(p.peek(), diag.UnexpectedToken,
			"expected \"{\" to open the config block, found %s", describe(p.peek()))
		return p.badFrom(c.Keyword, c.Subject)
	}
	c.Block = p.parseBlock()
	p.endDecl("a config block")
	return c
}

// parseVar is `[ "private" ] [ "secret" ] "var" <ident> [ = Expr ]`.
//
// The value is optional only where the line ends after the name: `var user`
// is a required var, which a flow's scenario or an item's caller supplies,
// while `var user "bob"` is still a missing "=". The checker rejects a
// required var where nothing can supply one.
//
// badFrom already drops a zero token, so the optional modifiers need no branch
// on the recovery paths.
func (p *parser) parseVar() ast.Decl {
	v := &ast.VarDecl{}
	if p.atWord("private") {
		v.Private = p.next()
	}
	if p.atWord("secret") {
		v.Secret = p.next()
	}
	v.Keyword = p.next()

	name, ok := p.expectIdent("a variable name")
	if !ok {
		return p.badFrom(v.Private, v.Secret, v.Keyword)
	}
	v.Name = name

	if p.atBoundary() {
		return v
	}
	assign, ok := p.expect(token.Assign, "\"=\" and a value")
	if !ok {
		return p.badFrom(v.Private, v.Secret, v.Keyword, v.Name)
	}
	v.Assign = assign
	v.Value = p.parseExpr()
	p.endDecl("a var declaration")
	return v
}

// parseStep is `step "name" { Action StepStmt... }`.
//
// The body is read as a flat sequence and the shape rules are reported
// afterwards -- missing-action, duplicate-action, action-not-first -- rather
// than being enforced by the descent. A strict `Action` then `{ StepStmt }`
// turns a step whose author wrote `expect` above `get` into a cascade of
// unexpected tokens from the first line onward; this way one mistake produces
// one diagnostic and the rest of the step still lands in the tree.
//
// `step "name" = auth.login { ... }` is the other form, a step that calls a
// collection item: the "=" after the name decides it, and parseStepCall reads
// the rest.
func (p *parser) parseStep() ast.Decl {
	s := &ast.StepDecl{Keyword: p.next()}

	name, ok := p.expectIdentOrString("a step id, like log_in")
	if !ok {
		return p.badFrom(s.Keyword)
	}
	labelAs, label := p.parseLabel()
	if p.at(token.Assign) {
		return p.parseStepCall(s.Keyword, name, labelAs, label)
	}

	body := p.parseStepBody("step", name)
	if body == nil {
		return p.badFrom(s.Keyword, name, labelAs, label)
	}
	body.Keyword, body.Name, body.LabelAs, body.Label = s.Keyword, name, labelAs, label
	p.endDecl("a step")
	return body
}

// parseStepBody is a step's `"{" Action { StepStmt } "}"`, shared with a
// collection's request declaration so both hold the same shape rules with the
// same diagnostics. what is "step" or "request", and name is what the
// missing-action diagnostic points at. It returns nil, having consumed
// nothing, when there is no "{".
func (p *parser) parseStepBody(what string, name token.Token) *ast.StepDecl {
	return p.parseStepBodyWith(what, name, nil, nil)
}

// parseStepBodyWith is parseStepBody with head, when it is not nil, reading
// what an item writes between its "{" and its action -- its input vars --
// before the step's own loop starts. A head also makes it an item, whose lines
// end at its first scenario: tail reads from there to the "}".
func (p *parser) parseStepBodyWith(what string, name token.Token, head, tail func(*ast.StepDecl)) *ast.StepDecl {
	s := &ast.StepDecl{}
	open, ok := p.expect(token.LBrace, "\"{\" to open the "+what)
	if !ok {
		return nil
	}
	s.LBrace = open
	if head != nil {
		head(s)
	}

	var firstAction token.Span // where the action block already seen began
	sawStmt := false

	for !p.at(token.RBrace) && !p.at(token.EOF) {
		before := p.i

		if tail != nil && p.atWord("scenario") {
			tail(s)
			break
		}

		if action, isAction := p.tryParseAction(); isAction {
			switch {
			case firstAction.IsZero():
				firstAction = action.Span()
				s.Action = action
				if sawStmt {
					p.errorf(tokenAt(action), diag.ActionNotFirst,
						"a step's action block must come before its statements").
						Hintf("move this above the expect, var, retry and timeout lines")
				}
			default:
				p.errorf(tokenAt(action), diag.DuplicateAction,
					"a step has exactly one action block").
					Hintf("the first one is at line %d; a second action means a second step", firstAction.Line)
				// The duplicate still has to live somewhere or the file would
				// not round-trip, and a Bad in the body is where a consumer
				// will look for it.
				s.Body = append(s.Body, badOf(action))
			}
		} else {
			// No nil check: every branch of parseStepStmt returns a node, and
			// recoverTo is the one it returns when nothing parsed -- a Bad that
			// has to reach the body or the file would not round-trip.
			sawStmt = true
			s.Body = append(s.Body, p.parseStepStmt())
		}

		if p.i == before {
			s.Body = append(s.Body, &ast.Bad{Toks: []token.Token{p.consumeRaw()}})
		}
	}

	if p.at(token.EOF) {
		p.unclosed(open, what)
	} else {
		s.RBrace = p.next()
	}

	if isNilAction(s.Action) {
		// A step's type comes from its action, so a step without one has no
		// type and nothing to run. The span is the step's name, because that
		// is the line an author will go to.
		p.errorf(name, diag.MissingAction, "%s %s has no action block", what, name.Text).
			Hintf("a step does one of: an HTTP verb (get, post, ...), run \"<command>\", browser { ... }, or db <url> { ... }")
	}
	return s
}

// expectIdentOrString consumes the name of a collection, a scenario or a step.
//
// The name is a snake_case id, an identifier. A quoted string is the old form,
// read still so that artemis migrate can rewrite it and front can report it as
// quoted-name. An interpolated string is not a name: a step's identity is what
// the report prints and what a trace file is named after, so it has to be
// fixed at parse time.
func (p *parser) expectIdentOrString(what string) (token.Token, bool) {
	if p.at(token.String) || p.at(token.Ident) {
		return p.next(), true
	}
	if p.at(token.StringStart) {
		t := p.peek()
		x := p.parseInterp()
		p.errorf(t, diag.UnexpectedToken, "expected %s, found an interpolated string", what).
			Hintf("a name is fixed at parse time, because it is what the report prints")
		// An interpolated string is several tokens and the name slot holds
		// one, so they are fused into a single synthetic token carrying all
		// of their source. The scenario or step then parses normally -- one
		// diagnostic, and the block after the name is still checked -- and no
		// byte is lost, which a tree-shaped alternative would have cost a
		// field on every node for a mistake almost nobody makes.
		return fuse(x.Tokens(nil)), true
	}
	p.errorf(p.peek(), diag.UnexpectedToken, "expected %s, found %s", what, describe(p.peek()))
	return token.Token{}, false
}

// fuse collapses several tokens into one whose Source is theirs, for a
// position in the tree that holds a single token and was handed more than one.
//
// Kind is Invalid so that nothing downstream mistakes the result for a usable
// name: a step whose name did not parse has no identity, and silently handing
// back the first fragment would put a wrong label in the result tree.
func fuse(toks []token.Token) token.Token {
	if len(toks) == 0 {
		return token.Token{}
	}
	if len(toks) == 1 {
		return toks[0]
	}

	var lead strings.Builder
	token.WriteTrivia(&lead, toks[0].Leading)
	full := token.Source(toks)

	spans := make([]token.Span, 0, len(toks))
	for _, t := range toks {
		spans = append(spans, t.Span)
	}

	return token.Token{
		Kind:    token.Invalid,
		Text:    full[lead.Len():],
		Code:    string(diag.UnexpectedToken),
		Message: "this is several tokens where one name was wanted",
		Span:    ast.Join(spans...),
		Leading: toks[0].Leading,
	}
}

// badFrom builds a Bad node from tokens already consumed plus whatever
// recovery skips, so an abandoned declaration keeps every byte it read.
func (p *parser) badFrom(consumed ...token.Token) *ast.Bad {
	bad := &ast.Bad{}
	for _, t := range consumed {
		if !t.Span.IsZero() || t.Text != "" {
			bad.Toks = append(bad.Toks, t)
		}
	}
	bad.Toks = append(bad.Toks, p.recoverTo().Toks...)
	return bad
}

// badOf re-wraps a parsed node's tokens as a Bad, for a construct that parsed
// but is not allowed where it appeared.
func badOf(n ast.Node) *ast.Bad { return &ast.Bad{Toks: n.Tokens(nil)} }

// tokenAt is a node's first token, for a diagnostic that wants to point at the
// start of a construct rather than at its whole span.
func tokenAt(n ast.Node) token.Token { return firstToken(n) }

func firstToken(n ast.Node) token.Token {
	if toks := n.Tokens(nil); len(toks) > 0 {
		return toks[0]
	}
	return token.Token{}
}

// isNilAction reports whether a step has no action, typed nil included.
func isNilAction(a ast.Action) bool {
	if a == nil {
		return true
	}
	switch v := a.(type) {
	case *ast.Request:
		return v == nil
	case *ast.Run:
		return v == nil
	case *ast.DB:
		return v == nil
	case *ast.Browser:
		return v == nil
	case *ast.Bad:
		return v == nil
	}
	return false
}
