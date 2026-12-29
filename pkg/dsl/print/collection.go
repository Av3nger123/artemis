package print

import (
	"strings"

	"artemis/pkg/dsl/ast"
	"artemis/pkg/dsl/token"
)

// collection always breaks, like a scenario, with a blank line between items.
func (c *canon) collection(k *ast.Collection) {
	head := join(" ", k.Keyword.Text, k.Name.Text, k.LabelAs.Text, k.Label.Text)
	if len(k.Items) == 0 && !hasComment(k) {
		c.line(toks(k.Keyword, k.Name, k.LabelAs, k.Label, k.LBrace, k.RBrace), join(" ", head, braces(k.LBrace, k.RBrace)))
		return
	}
	c.line(toks(k.Keyword, k.Name, k.LabelAs, k.Label, k.LBrace), join(" ", head, k.LBrace.Text))
	c.w.in()
	c.w.suppress()
	for i, d := range k.Items {
		if i > 0 {
			c.w.blank()
		}
		c.decl(d)
	}
	c.w.outd()
	c.close(k.RBrace)
}

// params renders `(sku, qty = 1, secret password)`. The commas are layout, so
// the ones the author wrote are not consulted.
func (c *canon) params(ps *ast.Params) string {
	if ps == nil {
		return "()"
	}
	parts := make([]string, 0, len(ps.List))
	for _, p := range ps.List {
		s := join(" ", p.Secret.Text, p.Name.Text)
		if p.Default != nil {
			s += " = " + c.expr(p.Default)
		}
		parts = append(parts, s)
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// requestDecl prints exactly as a step does, with `request name(params)` --
// or `command name` for an item with no list -- as the head. An item's input
// vars come first, a paragraph of their own above the action, and each of its
// scenarios is a paragraph below its own lines.
func (c *canon) requestDecl(r *ast.RequestDecl) {
	head := r.Keyword.Text + " " + r.Name.Text
	if r.Params != nil {
		head += c.params(r.Params)
	}
	head = join(" ", head, r.LabelAs.Text, r.Label.Text)
	lead := append(toks(r.Keyword, r.Name), nodeToks(r.Params)...)
	lead = append(lead, toks(r.LabelAs, r.Label)...)
	items := stepItems(&ast.StepDecl{Action: r.Action, Body: r.Body})
	if len(items) == 0 && len(r.Inputs) == 0 && len(r.Scenarios) == 0 && !hasComment(r) {
		c.line(append(lead, toks(r.LBrace, r.RBrace)...), join(" ", head, braces(r.LBrace, r.RBrace)))
		return
	}
	c.line(append(lead, toks(r.LBrace)...), join(" ", head, r.LBrace.Text))
	c.w.in()
	c.w.suppress()
	for _, v := range r.Inputs {
		c.varDecl(v)
	}
	if len(r.Inputs) > 0 && len(items) > 0 {
		c.w.blank()
	}
	for _, it := range items {
		switch v := it.(type) {
		case ast.Action:
			c.action(v)
		case ast.Stmt:
			c.stmt(v)
		}
	}
	for _, s := range r.Scenarios {
		c.w.blank()
		c.decl(s)
	}
	c.w.outd()
	c.close(r.RBrace)
}

// useDecl is `use a.b as x`, or `step "name" = a.b as x`, and, when there is
// a block, its lines.
func (c *canon) useDecl(u *ast.UseDecl) {
	head := join(" ", u.Step.Text, u.Name.Text, u.LabelAs.Text, u.Label.Text, u.Assign.Text, u.Keyword.Text,
		u.Collection.Text+u.Dot.Text+u.Item.Text+u.ScenarioDot.Text+u.Scenario.Text, u.As.Text, u.Alias.Text)
	lead := toks(u.Step, u.Name, u.LabelAs, u.Label, u.Assign, u.Keyword, u.Collection, u.Dot, u.Item, u.ScenarioDot, u.Scenario, u.As, u.Alias)
	if u.LBrace.Text == "" {
		c.line(lead, head)
		return
	}
	c.useLines(append(lead, u.LBrace), head, u.LBrace, u.Lines, u.RBrace)
}

// useLines renders `head { ... }` for a use block or an item's scenario. A block of
// only one-line fields -- arguments, `header "X" = v` -- that fits the margin
// stays inline, as a request block does; anything else breaks one line per
// entry. lead is the head's tokens, the opening brace included.
func (c *canon) useLines(lead []token.Token, head string, lb token.Token, lines []ast.Stmt, rb token.Token) {
	if s, ok := c.inlineUseLines(lb, lines, rb); ok && len(head)+1+len(s) <= c.w.width() {
		all := lead
		for _, l := range lines {
			all = append(all, nodeToks(l)...)
		}
		c.line(append(all, toks(rb)...), join(" ", head, s))
		return
	}
	c.line(lead, join(" ", head, lb.Text))
	c.w.in()
	c.w.suppress()
	for _, l := range lines {
		c.stmt(l)
	}
	c.w.outd()
	c.close(rb)
}

// inlineUseLines is such a block on one line, or false when its shape
// does not allow that: a comment inside it, or a line that is not a plain
// field.
func (c *canon) inlineUseLines(lb token.Token, lines []ast.Stmt, rb token.Token) (string, bool) {
	if hasCommentTrivia(lb.Trailing) || hasCommentTrivia(rb.Leading) {
		return "", false
	}
	if len(lines) == 0 {
		return braces(lb, rb), true
	}
	parts := make([]string, 0, len(lines))
	for _, l := range lines {
		f, ok := l.(*ast.Field)
		if !ok || f.Block != nil || hasComment(f) {
			return "", false
		}
		parts = append(parts, assign(join(" ", f.Name.Text, c.expr(f.Key)), f.Assign, c.expr(f.Value)))
	}
	return lb.Text + " " + strings.Join(parts, ", ") + " " + rb.Text, true
}
