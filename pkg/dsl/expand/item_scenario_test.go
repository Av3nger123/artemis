package expand

import (
	"strings"
	"testing"

	"artemis/pkg/dsl/ast"
	"artemis/pkg/dsl/diag"
	"artemis/pkg/dsl/parser"
)

// docsWith is a collection whose upload request holds the given scenarios.
func docsWith(scenarios string) string {
	return `collection docs {
  request upload as "Upload" {
    var token
    var path = "a.png"
    private var kind = "image"

    post "/up" {
      header "Authorization" = "Bearer ${token}"
      multipart "file" = file(path)
      multipart "files" = file("one")
      multipart "files" = file("two")
    }
    expect status == 200
    var document_id = body.document_id
    var pages = body.pages
` + scenarios + `  }

  request plain {
    get "/plain"
  }

  command shell {
    var arg = "a"
    run "echo" { args = [arg] }
    expect exit_code == 0
    scenario other { arg = "b", expect stdout contains "b" }
  }
}
`
}

const textFile = `
    scenario text_file as "Upload a text file" {
      path = "note.txt"
      drop expects
      drop vars
      expect status == 415
      var code = body.code
    }
`

// callDocs expands a flow of the given lines over docsWith(scenarios).
func callDocs(t *testing.T, scenarios, lines string) (string, string) {
	t.Helper()
	return run(t, map[string]string{
		"docs.art": docsWith(scenarios),
		"main.art": "import \"docs.art\"\n\nscenario \"s\" {\n  var token = \"t\"\n" + lines + "}\n",
	})
}

func has(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !contains(got, w) {
			t.Errorf("missing %s in\n%s", w, got)
		}
	}
}

func hasNot(t *testing.T, got string, not ...string) {
	t.Helper()
	for _, w := range not {
		if contains(got, w) {
			t.Errorf("%s should be gone from\n%s", w, got)
		}
	}
}

func TestACallAppliesTheScenario(t *testing.T) {
	got, diags := callDocs(t, textFile, "  step a = docs.upload.text_file {}\n")
	noDiags(t, diags)
	has(t, got, `step a as "Upload a text file"`, `file("note.txt")`, "expect status == 415", "code = body.code", `"Bearer ${token}"`)
	hasNot(t, got, "status == 200", "document_id", "scenario text_file")

	got, diags = callDocs(t, textFile, "  step a = docs.upload {}\n")
	noDiags(t, diags)
	has(t, got, `step a as "Upload"`, `file("a.png")`, "status == 200", "document_id")
	hasNot(t, got, "415")
}

func TestScenarioLinesKeepTheStepInOrder(t *testing.T) {
	got, diags := callDocs(t, "\n    scenario more {\n      header \"X\" = path\n      expect body.ok\n      var extra = body.extra\n    }\n",
		"  step a = docs.upload.more { expect body.last }\n")
	noDiags(t, diags)
	last := -1
	for _, w := range []string{`post "/up"`, `header "X" = "a.png"`, "status == 200", "pages = body.pages", "expect body.ok", "extra = body.extra", "expect body.last"} {
		i := strings.Index(got, w)
		if i <= last {
			t.Fatalf("%s is missing or out of order in\n%s", w, got)
		}
		last = i
	}
}

func TestInputPrecedence(t *testing.T) {
	scen := "\n    scenario s { path = \"scenario\" }\n"
	for name, tc := range map[string]struct{ lines, want string }{
		"the step's value wins":              {"  var path = \"flow\"\n  step a = docs.upload.s { path = \"step\" }\n", `file("step")`},
		"then the scenario's":                {"  var path = \"flow\"\n  step a = docs.upload.s {}\n", `file("scenario")`},
		"then the flow's, with no scenario":  {"  var path = \"flow\"\n  step a = docs.upload {}\n", "file(path)"},
		"then the default, with no scenario": {"  step a = docs.upload {}\n", `file("a.png")`},
	} {
		got, diags := callDocs(t, scen, tc.lines)
		noDiags(t, diags)
		if !contains(got, tc.want) {
			t.Errorf("%s: want %s in\n%s", name, tc.want, got)
		}
	}
}

func TestAScenarioReadsTheRequestsInputs(t *testing.T) {
	got, diags := callDocs(t, "\n    scenario back { path = \"${token}.png\", multipart \"back\" = file(path), header \"K\" = kind }\n",
		"  step a = docs.upload.back { token = \"mine\" }\n")
	noDiags(t, diags)
	has(t, got, `multipart "back" = file("${"mine"}.png")`, `header "K" = "image"`)
}

func TestScenarioVars(t *testing.T) {
	// Its own var replaces the request's of that name, and outlives drop vars
	// wherever that is written.
	got, diags := callDocs(t, "\n    scenario a { var document_id = body.other }\n    scenario b {\n      var mine = body.mine\n      drop vars\n    }\n",
		"  step a = docs.upload.a {}\n  step b = docs.upload.b {}\n")
	noDiags(t, diags)
	hasNot(t, got, "document_id = body.document_id")
	has(t, got, "document_id = body.other", "mine = body.mine")
	if n := strings.Count(got, "pages = body.pages"); n != 1 {
		t.Errorf("pages is written %d times, want once: b drops it\n%s", n, got)
	}
	// The step's own drop vars removes the scenario's too.
	got, diags = callDocs(t, textFile, "  step a = docs.upload.text_file { drop vars }\n")
	noDiags(t, diags)
	hasNot(t, got, "code = body.code")
}

func TestStepLinesComeAfterTheScenarios(t *testing.T) {
	got, diags := callDocs(t, textFile, "  step a as \"Mine\" = docs.upload.text_file as bad {\n    drop expects\n    expect status == 422\n  }\n  step b {\n    get \"/x/${bad_code}\"\n  }\n")
	noDiags(t, diags)
	has(t, got, `step a as "Mine"`, "expect status == 422", "bad_code = body.code")
	hasNot(t, got, "415")
}

func TestAnUnlabelledScenarioShowsTheRequestsLabel(t *testing.T) {
	got, diags := callDocs(t, "\n    scenario s {}\n", "  step a = docs.upload.s {}\n")
	noDiags(t, diags)
	has(t, got, `step a as "Upload"`)
}

func TestUnknownScenario(t *testing.T) {
	for ref, want := range map[string]string{
		"docs.upload.text_fil": `did you mean "text_file"`,
		"docs.upload.zzz":      "text_file",
		"docs.plain.any":       "has no scenarios",
	} {
		files := map[string]string{"docs.art": docsWith(textFile), "main.art": "import \"docs.art\"\n\nscenario \"s\" {\n  var token = \"t\"\n  step a = " + ref + " {}\n}\n"}
		tree, _ := parser.Parse("main.art", files["main.art"])
		_, bag := Expand(tree, MapLoader(files))
		all := bag.All()
		if len(all) != 1 || all[0].Code != diag.UnknownItem {
			t.Errorf("%s: diagnostics = %v", ref, all)
			continue
		}
		if d := all[0]; !contains(d.Message+"\n"+d.Hint, want) || d.Span.Line != 5 || d.Span.Col != len("  step a = ")+strings.LastIndex(ref, ".")+2 {
			t.Errorf("%s: at %d:%d %s (%s), want %q", ref, d.Span.Line, d.Span.Col, d.Message, d.Hint, want)
		}
	}
}

func TestMultipartLinesReplaceEveryPartOfThatName(t *testing.T) {
	lines := "multipart \"files\" = file(\"x\")\n      multipart \"files\" = file(\"y\")"
	for name, tc := range map[string][2]string{
		"in a scenario": {"\n    scenario s {\n      " + lines + "\n    }\n", "  step a = docs.upload.s {}\n"},
		"in a step":     {"", "  step a = docs.upload {\n      " + lines + "\n    }\n"},
	} {
		got, diags := callDocs(t, tc[0], tc[1])
		noDiags(t, diags)
		hasNot(t, got, `file("one")`, `file("two")`)
		if x, y, f := strings.Index(got, `file("x")`), strings.Index(got, `file("y")`), strings.Index(got, `file("a.png")`); f < 0 || x < f || y < x {
			t.Errorf("%s: parts out of order in\n%s", name, got)
		}
	}
	// The step's lines replace the scenario's, as they do the request's.
	got, diags := callDocs(t, "\n    scenario s { multipart \"files\" = file(\"x\") }\n", "  step a = docs.upload.s { multipart \"files\" = file(\"z\") }\n")
	noDiags(t, diags)
	has(t, got, `file("z")`)
	hasNot(t, got, `file("x")`, `file("one")`)
}

func TestMultipartLineAddsAPart(t *testing.T) {
	got, diags := callDocs(t, "", "  step a = docs.upload { multipart \"back\" = \"b\" }\n")
	noDiags(t, diags)
	has(t, got, `multipart "back" = "b"`, `file("one")`, `file("two")`)
}

func TestAnInputNamedFormStillPasses(t *testing.T) {
	got, diags := run(t, map[string]string{
		"c.art":    "collection c {\n  request r {\n    var form\n    var multipart = \"m\"\n    get \"/${form}/${multipart}\"\n    scenario s { form = \"scen\" }\n  }\n}\n",
		"main.art": "import \"c.art\"\n\nscenario \"s\" {\n  step a = c.r { form = \"f\", multipart = \"g\" }\n  step b = c.r.s {}\n}\n",
	})
	noDiags(t, diags)
	has(t, got, `get "/${"f"}/${"g"}"`, `get "/${"scen"}/${"m"}"`)
}

func TestMultipartOnACommandIsAnError(t *testing.T) {
	_, diags := callDocs(t, "", "  step a = docs.shell { multipart \"f\" = \"x\" }\n")
	if !contains(diags, "main.art: bad-override: multipart") {
		t.Fatalf("got %s", diags)
	}
}

func TestACommandScenario(t *testing.T) {
	got, diags := callDocs(t, "", "  step a = docs.shell.other {}\n")
	noDiags(t, diags)
	has(t, got, `args = ["b"]`, "exit_code == 0", `stdout contains "b"`)
}

// faults is every diagnostic of a collection holding scenarios, with two
// flow steps calling the first of them when calls is set.
func faults(t *testing.T, scenarios string, calls bool) []diag.Diagnostic {
	t.Helper()
	src := "import \"docs.art\"\n\nscenario \"s\" {\n  var token = \"t\"\n"
	if calls {
		src += "  step a = docs.upload.s {}\n  step b = docs.upload.s {}\n"
	}
	files := MapLoader{"docs.art": docsWith(scenarios)}
	tree, _ := parser.Parse("main.art", src+"}\n")
	_, bag := Expand(tree, files)
	return bag.All()
}

// The first scenario line docsWith writes is this one.
const scenarioLine = 17

func TestScenarioFaultsAreReportedOnceAtTheirLine(t *testing.T) {
	for name, tc := range map[string]struct {
		line string
		code diag.Code
	}{
		"unknown name":        {"header \"X\" = nope", diag.UnknownIdentifier},
		"unknown name, value": {"path = nope", diag.UnknownIdentifier},
		"unknown root":        {"expect statu == 1", diag.UnknownField},
		"unknown input":       {"pth = \"x\"", diag.UnknownArgument},
		"private input":       {"kind = \"x\"", diag.PrivateInput},
		"input set twice":     {"path = \"x\", path = \"y\"", diag.DuplicateArgument},
		"drop after expect":   {"expect status == 1, drop expects", diag.DropAfterExpect},
		"output named a root": {"var status = body.x", diag.RootCapture},
	} {
		for _, calls := range []bool{false, true} {
			all := faults(t, "    scenario s {\n      "+tc.line+"\n    }\n", calls)
			if len(all) != 1 || all[0].Code != tc.code {
				t.Errorf("%s (called: %v): diagnostics = %v, want one %s", name, calls, all, tc.code)
				continue
			}
			if d := all[0]; d.Span.File != "docs.art" || d.Span.Line != scenarioLine || d.Span.Via != 0 {
				t.Errorf("%s: at %s:%d via %d, want docs.art:%d", name, d.Span.File, d.Span.Line, d.Span.Via, scenarioLine)
			}
		}
	}
}

func TestHeaderInACommandScenarioIsAnError(t *testing.T) {
	src := strings.Replace(docsWith(""), `arg = "b",`, `header "X" = "1",`, 1)
	tree, _ := parser.Parse("docs.art", src)
	_, bag := Expand(tree, MapLoader{})
	if all := bag.All(); len(all) != 1 || all[0].Code != diag.BadOverride {
		t.Errorf("diagnostics = %v", all)
	}
}

// A mistake in the request is one error, not one more for each scenario.
func TestARequestsFaultIsNotRepeatedByItsScenarios(t *testing.T) {
	src := strings.Replace(docsWith(textFile+"    scenario b {}\n"), "expect status == 200", "expect statu == 200", 1)
	tree, _ := parser.Parse("docs.art", src)
	_, bag := Expand(tree, MapLoader{})
	if all := bag.All(); len(all) != 1 {
		t.Errorf("diagnostics = %v", all)
	}
}

func TestAMissingInputNamesTheScenarioCalled(t *testing.T) {
	_, diags := run(t, map[string]string{
		"docs.art": docsWith(textFile),
		"main.art": "import \"docs.art\"\n\nscenario \"s\" {\n  step a = docs.upload.text_file {}\n}\n",
	})
	if !contains(diags, "docs.upload.text_file needs token") {
		t.Fatalf("got %s", diags)
	}
}

func TestAScenarioLineKeepsItsPlaceAndItsChain(t *testing.T) {
	files := MapLoader{"docs.art": docsWith(textFile)}
	tree, _ := parser.Parse("main.art", "import \"docs.art\"\n\nscenario \"s\" {\n  var token = \"t\"\n  step a = docs.upload.text_file {}\n}\n")
	res, bag := Expand(tree, files)
	if bag.HasErrors() {
		t.Fatal(bag.All())
	}
	if u := res.Uses[0]; u.Ref != "docs.upload.text_file" || u.Item.Line != scenarioLine {
		t.Errorf("use = %s at %d", u.Ref, u.Item.Line)
	}
	found := false
	ast.Inspect(res.File, func(n ast.Node) {
		if x, ok := n.(*ast.Expect); ok {
			found = true
			sp := x.Span()
			if sp.File != "docs.art" || sp.Line != 21 {
				t.Errorf("expect at %s:%d, want docs.art:21", sp.File, sp.Line)
			}
			if ch := res.Chain(sp); len(ch) != 1 || ch[0].Line != 5 {
				t.Errorf("chain = %v, want the step on line 5", ch)
			}
		}
	})
	if !found {
		t.Error("no expect in the step")
	}
}

// A value reads the inputs above the one it sets, as a default does, and the
// error says that rather than to add an input that is there.
func TestAScenarioValueReadsTheInputsAbove(t *testing.T) {
	coll := func(line string) string {
		return "collection docs {\n  request get_it {\n    var p = \"x\"\n    var q = \"y\"\n    get \"/${p}/${q}\"\n    scenario s { " + line + " }\n  }\n}\n"
	}
	flow := "import \"docs.art\"\n\nscenario \"s\" {\n  step a = docs.get_it.s {}\n}\n"
	got, diags := run(t, map[string]string{"docs.art": coll("q = p"), "main.art": flow})
	noDiags(t, diags)
	has(t, got, `"/${"x"}/${"x"}"`)

	tree, _ := parser.Parse("main.art", flow)
	_, bag := Expand(tree, MapLoader{"docs.art": coll("p = q")})
	if all := bag.All(); len(all) != 1 || all[0].Message != `unknown name "q"` || !strings.HasPrefix(all[0].Hint, "q is an input too, but") {
		t.Errorf("diags = %+v", all)
	}
}
