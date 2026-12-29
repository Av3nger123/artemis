package parser

import (
	"strings"
	"testing"

	"artemis/pkg/dsl/ast"
	"artemis/pkg/dsl/diag"
)

const uploadSrc = `collection documents {
  request upload_file as "Upload" {
    var token
    var path = "a.png"

    post "/documents" {
      header "Authorization" = "Bearer ${token}"
      multipart "file" = file(path)
    }
    expect status == 200
    var document_id = body.document_id

    # a note kept with the scenario
    scenario w2 { path = "w2.pdf" }

    scenario text_file as "Upload a text file" {
      path = "note.txt" # why
      multipart "back" = file(path)
      header "X" = "1"
      body.a.b = 2
      drop expects
      drop vars
      expect status == 415
      var code = body.code
    }
    scenario empty {}
  }
}
`

func TestItemScenarioKeepsItsSource(t *testing.T) {
	r := mustParse(t, uploadSrc).Scenarios[0].(*ast.Collection).Items[0].(*ast.RequestDecl)
	if len(r.Scenarios) != 3 || len(r.Body) != 2 {
		t.Fatalf("%d scenarios and %d body lines, want 3 and 2", len(r.Scenarios), len(r.Body))
	}
	s := r.Scenarios[1].(*ast.ItemScenario)
	if s.Name.Value != "text_file" || s.Label.Value != "Upload a text file" {
		t.Errorf("scenario = %s as %q", s.Name.Value, s.Label.Value)
	}
	if len(s.Lines) != 8 {
		t.Fatalf("%d lines, want 8", len(s.Lines))
	}
	if c, ok := s.Lines[7].(*ast.Capture); !ok || c.Name.Value != "code" {
		t.Errorf("last line is %T, want the var", s.Lines[7])
	}
	seen := 0
	ast.Inspect(r, func(n ast.Node) {
		if _, ok := n.(*ast.ItemScenario); ok {
			seen++
		}
	})
	if seen != 3 {
		t.Errorf("a walk of the request reached %d scenarios, want 3", seen)
	}
}

func TestALineAfterAScenarioSaysScenariosComeLast(t *testing.T) {
	for _, late := range []string{"expect status == 200", "var x = body.x", "timeout = \"5s\"", "get \"/late\""} {
		src := "collection c {\n  request r {\n    get \"/\"\n    scenario a {}\n    " + late + "\n    scenario b {}\n  }\n}\n"
		f, bag := Parse("t.art", src)
		if got := ast.Source(f); got != src {
			t.Errorf("%s: round trip gave %q", late, got)
		}
		all := bag.All()
		if len(all) != 1 || !strings.Contains(all[0].Message, "scenarios come last") || all[0].Span.Line != 5 {
			t.Errorf("%s: diagnostics = %v", late, all)
		}
	}
}

func TestBrokenItemScenarioStillRoundTrips(t *testing.T) {
	for _, src := range []string{
		"collection c {\n  request r {\n    get \"/\"\n    scenario\n  }\n}\n",
		"collection c {\n  request r {\n    get \"/\"\n    scenario a\n    scenario b { x = }\n  }\n}\n",
		"collection c {\n  request r {\n    get \"/\"\n    scenario a { 5 var }\n  }\n}\n",
		"collection c {\n  request r {\n    get \"/\"\n    scenario a {\n",
		"collection c {\n  request r {\n    scenario a {}\n  }\n}\n",
		"flow f {\n  step a = c.r. {}\n}\n",
	} {
		f, bag := Parse("t.art", src)
		if !bag.HasErrors() {
			t.Errorf("%q: expected a diagnostic", src)
		}
		if got := ast.Source(f); got != src {
			t.Errorf("%q: round trip gave %q", src, got)
		}
	}
}

// A step holds no scenarios: the word there is still a misspelled field.
func TestAStepHoldsNoScenario(t *testing.T) {
	_, bag := Parse("t.art", "flow f {\n  step a {\n    get \"/\"\n    scenario b {}\n  }\n}\n")
	if !bag.HasErrors() {
		t.Fatal("a scenario in a step parsed")
	}
}

func TestCallNamesAScenario(t *testing.T) {
	f := mustParse(t, "flow f {\n  step a = documents.upload.text_file as x { token = \"t\" }\n  step b = documents.upload {}\n}\n")
	body := f.Scenarios[0].(*ast.Flow).Body
	a, b := body[0].(*ast.UseDecl), body[1].(*ast.UseDecl)
	if a.Ref() != "documents.upload.text_file" || a.Scenario.Value != "text_file" || a.Alias.Value != "x" {
		t.Errorf("a = %s, scenario %s, as %s", a.Ref(), a.Scenario.Value, a.Alias.Value)
	}
	if b.Ref() != "documents.upload" || b.Scenario.Text != "" {
		t.Errorf("b = %s, scenario %q", b.Ref(), b.Scenario.Value)
	}
}

func TestAScenarioWithNoBlockIsReported(t *testing.T) {
	_, bag := Parse("t.art", "collection c {\n  request r {\n    get \"/\"\n    scenario a\n  }\n}\n")
	if all := bag.All(); len(all) != 1 || all[0].Code != diag.UnexpectedToken {
		t.Errorf("diagnostics = %v", all)
	}
}
