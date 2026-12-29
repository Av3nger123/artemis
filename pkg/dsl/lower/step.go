package lower

import (
	"fmt"
	"strings"
	"time"

	"artemis/pkg/dsl/ast"
	"artemis/pkg/dsl/check"
	"artemis/pkg/dsl/token"
	"artemis/pkg/eval"
	"artemis/pkg/shared/models"
)

// registryKeys maps the step type the checker inferred to the type string an
// executor is registered under.
//
// They are two namespaces and the table stays, even though ART-40 closed the
// last gap in it: pkg/steps/execstep registered itself as "exec" while a YAML
// `type: exec` had to reach it, and became "terminal" when YAML left the run
// path. This is still the only place in the front end that knows a registry
// key at all, which is what keeps the checker free to name a step type
// whatever reads best.
var registryKeys = map[check.StepType]string{
	check.API:      "api",
	check.Terminal: "terminal",
	check.Browser:  "browser",
	check.DB:       "db",
}

// TypeKey is the registry key a step of type t dispatches on, and whether there
// is one. A step whose action is missing or did not parse has no key: there is
// nothing to run it with, and the parser has already said so.
func TypeKey(t check.StepType) (string, bool) {
	k, ok := registryKeys[t]
	return k, ok
}

// Step is one lowered `step`: the node the registry dispatches on.
//
// Exactly one of Request, Run, Acts and DB is set, and which one is decided by Type,
// so a consumer switches on one thing rather than three. The expects and the
// captures are expressions evaluated against what the step observed; the action
// and the policy are expressions evaluated against the scenario's scope, which
// is what Model does.
type Step struct {
	// Name is what ART-1's result tree records and what the console report
	// prints a line for: the step's label, or its id when it has none.
	Name string

	// ID is the step's id, which its trace file is named after, and Label its
	// label, "" when it has none.
	ID, Label string

	// Type is the registry key: "api", "terminal", "browser" or "db". See
	// registryKeys.
	Type string

	// Line is the line the `step` keyword sits on -- what a step that could not
	// run at all points at, and the fallback for an assertion with no line of
	// its own (ART-12).
	Line int
	// File is the file Line is a line of, when that is not the scenario's own
	// file: a step a use brought in was written in a collection. Empty for
	// everything written where it runs, so nothing that never meets a
	// collection changes.
	File string

	// Timeout is `timeout = "5s"`, nil when the step wrote none. It is rendered
	// onto models.Step.Timeout and read by ART-16's AttemptTimeout, so the
	// default belongs to the step type and not to anything here.
	Timeout ast.Expr

	// Retry is `retry { times, delay }`, read through models.Retry's Attempts()
	// and Wait() once Model has evaluated it.
	Retry Retry

	// Request is the action of an api step, nil otherwise.
	Request *Request

	// Run is the action of a terminal step, nil otherwise.
	Run *Run

	// DB is the action of a db step, nil otherwise.
	DB *DB

	// Acts are the actions of a browser step, nil otherwise. Model evaluates
	// them onto models.Step.Browser, which pkg/steps/browserstep performs
	// against the page the scenario's session owns.
	Acts []*Act

	// Expects are the step's `expect` statements in source order, one assertion
	// each.
	Expects []*Expect

	// Captures are the step's `capture` statements in source order.
	Captures []*Capture

	// Needs are the captures of earlier steps this step reads, in the order
	// it reads them. A teardown step whose needs are not all in scope did not
	// have the thing it would clean up, and is skipped.
	Needs []string

	// Missing are the required inputs nothing gave a value to. Only a run of a
	// whole collection sets it: any other call without one does not compile.
	// Model fails on it, so the step fails and nothing is sent.
	Missing []string

	// secretNames are the bindings declared `secret` and in scope for this
	// step: the scenario's secret vars, plus the secret captures of the steps
	// above this one. ART-54.
	secretNames map[string]bool
}

// Retry is `retry { times = 3, delay = "2s" }` with both values still
// expressions. It lowers onto models.Retry, which already owns what a retry
// means: Attempts() is at least one however the number came out, and Wait() is
// the gap between two attempts.
type Retry struct {
	Times ast.Expr
	Delay ast.Expr
	Line  int
}

// Model is the models.Step an executor.Executor takes.
//
// This is the whole of the contract between this package and pkg/executor, and
// it is one function on purpose: everything the runtime needs that models.Step
// has a field for is filled in here, and everything it does not -- the expects,
// the captures -- stays on the Step and is asked for separately.
//
// env is the scenario's scope with no roots on it: a URL, a command or a retry
// count may read a var or an earlier step's capture, and cannot read this step's
// own status. Call it once per step, before the first attempt: the policy has to
// be known before anything runs, and nothing it evaluates changes between
// attempts.
func (s *Step) Model(env *eval.Env) (models.Step, error) {
	out := models.Step{
		Name: s.Name,
		Type: s.Type,
		Line: s.Line,
	}
	if len(s.Missing) > 0 {
		return out, fmt.Errorf("needs %s", strings.Join(s.Missing, ", "))
	}

	timeout, err := duration(s.Timeout, env)
	if err != nil {
		return out, fmt.Errorf("step %q: timeout: %w", s.Name, err)
	}
	out.Timeout = timeout

	if out.Retry, err = s.Retry.Model(env); err != nil {
		return out, fmt.Errorf("step %q: %w", s.Name, err)
	}

	switch {
	case s.Request != nil:
		if out.Request, out.Secrets, err = s.Request.Model(env); err != nil {
			return out, fmt.Errorf("step %q: %w", s.Name, err)
		}
	case s.Run != nil:
		if out.Exec, out.Secrets, err = s.Run.Model(env); err != nil {
			return out, fmt.Errorf("step %q: %w", s.Name, err)
		}
	case s.DB != nil:
		if out.DB, out.Secrets, err = s.DB.Model(env); err != nil {
			return out, fmt.Errorf("step %q: %w", s.Name, err)
		}
	case s.Acts != nil:
		if out.Browser, out.Secrets, err = browserModel(s.Acts, env, s.secretNames); err != nil {
			return out, fmt.Errorf("step %q: %w", s.Name, err)
		}
	}
	// The observation half of the marks, which no action knows about: it is
	// driven by where a secret capture read its value *from*. See observed.go.
	obs := s.observed()
	out.Secrets.ObservedRoots, out.Secrets.ObservedPaths = obs.ObservedRoots, obs.ObservedPaths

	// Exactly one arm runs, and a step whose action did not parse runs none:
	// TypeKey already refused it, so there is nothing here to guard.
	return out, nil
}

// Model evaluates the retry policy.
//
// An absent `times` is one attempt and an absent `delay` is no wait, which is
// models.Retry's own reading of its zero value -- so a step with no `retry` and
// a step with `retry { times = 1 }` behave identically, as they should.
func (r Retry) Model(env *eval.Env) (models.Retry, error) {
	out := models.Retry{}

	if r.Times != nil {
		v, err := eval.Eval(r.Times, env)
		if err != nil {
			return out, fmt.Errorf("retry times: %w", err)
		}
		n, ok := wholeNumber(v)
		if !ok {
			return out, fmt.Errorf("retry times is %s, want a whole number", eval.Render(v))
		}
		out.Times = n
	}

	delay, err := duration(r.Delay, env)
	if err != nil {
		return out, fmt.Errorf("retry delay: %w", err)
	}
	out.Delay = delay

	// Wait() is asked here rather than left to the runner so that a delay that
	// came out of an expression and is not a duration stops the step before it
	// makes a request, which is what the checker does for a literal one.
	if _, err := out.Wait(); err != nil {
		return out, err
	}
	return out, nil
}

// wholeNumber reads v as a count. A float with a fraction is not one: `times =
// 2.5` is a mistake, and rounding it would be a quiet reinterpretation of what
// the scenario asked for.
func wholeNumber(v any) (int, bool) {
	f, ok := v.(float64)
	if !ok {
		return 0, false
	}
	n := int(f)
	if float64(n) != f {
		return 0, false
	}
	return n, true
}

// duration evaluates a duration position -- `timeout`, `retry`'s `delay`, an
// `expect`'s `within` -- to the string models.Step and models.Retry hold.
//
// It is kept as a string rather than parsed into a time.Duration because that is
// the field those two have, and because AttemptTimeout and Wait are the one
// place that decides what an unparseable or negative duration means. Parsing is
// still done here, so a bad duration stops the step rather than the attempt.
func duration(x ast.Expr, env *eval.Env) (string, error) {
	if x == nil {
		return "", nil
	}
	v, err := eval.Eval(x, env)
	if err != nil {
		return "", err
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s is not a duration (want something like \"500ms\" or \"5s\")", eval.Render(v))
	}
	if _, err := time.ParseDuration(s); err != nil {
		return "", fmt.Errorf("%q is not a duration (want something like \"500ms\" or \"5s\")", s)
	}
	return s, nil
}

// step lowers one step: its type, its action, its statements.
//
// The statements are walked with ast.Children, which is the action and the
// statements in *source* order, so the expects come out in the order they were
// written whether or not they were written after the action block.
func step(d *ast.StepDecl, info *check.Info, secrets map[string]bool) (*Step, error) {
	// check.TypeOf, not a fourth switch on the action's Go type: the checker
	// exports it pure precisely so that the lowerer and the encoder cannot
	// disagree with it about what a step is.
	t := check.TypeOf(d.Action)
	key, ok := TypeKey(t)
	if !ok {
		// A step with no action, or one whose action did not parse. The parser
		// reported it; reaching here means the tree was not checked.
		return nil, fmt.Errorf("step %q has no action to run", d.Name.Value)
	}

	out := &Step{
		Name:        ast.Display(d.Name, d.Label),
		ID:          d.Name.Value,
		Label:       d.Label.Value,
		Type:        key,
		Line:        d.Keyword.Span.Line,
		File:        d.Keyword.Span.File,
		secretNames: secrets,
	}

	for _, it := range ast.Children(d) {
		switch it := it.(type) {
		case *ast.Request:
			out.Request = request(it)
			out.Request.secretNames = secrets
		case *ast.Run:
			out.Run = runAction(it)
			out.Run.secretNames = secrets
		case *ast.DB:
			out.DB = dbAction(it)
			out.DB.secretNames = secrets
		case *ast.Browser:
			out.Acts = acts(it)
		case *ast.Expect:
			out.Expects = append(out.Expects, expect(it, t, info, secrets))
		case *ast.Capture:
			if it.Name.Kind != token.Ident {
				continue // the parser reported a capture with no name.
			}
			out.Captures = append(out.Captures, &Capture{
				Name:  it.Name.Value,
				Value: it.Value,
				Line:  it.Name.Span.Line,
				File:  it.Name.Span.File,
			})
		case *ast.Field:
			stepField(out, it)
		}
	}
	return out, nil
}

// stepField lowers the two statements that are fields of the step itself:
// `timeout = "5s"` and `retry { ... }`.
func stepField(out *Step, f *ast.Field) {
	if f.Name.Kind != token.Ident {
		return
	}
	switch f.Name.Value {
	case "timeout":
		out.Timeout = f.Value
	case "retry":
		out.Retry.Line = f.Name.Span.Line
		for _, rf := range fields(f.Block) {
			if rf.Name.Kind != token.Ident {
				continue
			}
			switch rf.Name.Value {
			case "times":
				out.Retry.Times = rf.Value
			case "delay":
				out.Retry.Delay = rf.Value
			}
		}
	}
	// Any other name is an unknown field the checker reported.
}

// text evaluates an expression to the string a models field holds.
//
// eval.Render is what makes it ART-6's rules unchanged: a number renders as
// written rather than as 42.000000, an object renders as compact JSON, and so a
// URL and a failure message agree about what a captured value looks like.
func text(x ast.Expr, env *eval.Env) (string, error) {
	if x == nil {
		return "", nil
	}
	v, err := eval.Eval(x, env)
	if err != nil {
		return "", err
	}
	return eval.Render(v), nil
}

// trimmed is text with surrounding space removed, for the positions where a
// stray space is certainly a mistake: a command's name, a header's name.
func trimmed(x ast.Expr, env *eval.Env) (string, error) {
	s, err := text(x, env)
	return strings.TrimSpace(s), err
}

// relativeTo clears every File that is root, the scenario's own file, so a
// file is named only where it differs from the one the scenario is in.
func (s *Step) relativeTo(root string) {
	s.File = otherFile(s.File, root)
	for _, e := range s.Expects {
		e.File = otherFile(e.File, root)
	}
	for _, c := range s.Captures {
		c.File = otherFile(c.File, root)
	}
	for _, a := range s.Acts {
		a.File = otherFile(a.File, root)
	}
}

// otherFile is file, or "" when it is root.
func otherFile(file, root string) string {
	if file == root {
		return ""
	}
	return file
}
