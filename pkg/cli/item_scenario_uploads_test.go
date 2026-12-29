package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// uploads pairs each request of documents_before.art with what replaced it
// in documents.art.
var uploads = [][2]string{
	{"upload", "upload"},
	{"upload_report", "upload.report"},
	{"upload_filed_report", "upload.filed_report"},
	{"upload_text_file", "upload.text_file"},
	{"upload_report_as_card", "upload.report_as_card"},
	{"upload_back_alone", "upload.back_alone"},
}

// uploadServer answers as the upload endpoint does, and records each request
// as one line: its address, its token and its parts in order.
func uploadServer(t *testing.T) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		line := r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization")
		mr, err := r.MultipartReader()
		if err != nil {
			t.Error(err)
			return
		}
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			line += fmt.Sprintf(" %s(%s)=%s", p.FormName(), p.FileName(), b)
		}
		mu.Lock()
		seen = append(seen, line)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		code, body := http.StatusOK, `{"document_id": "d1"}`
		switch {
		case strings.Contains(line, "back("):
			code, body = http.StatusBadRequest, `{"code": "front_missing"}`
		case strings.Contains(line, "note.txt"), strings.Contains(line, "kind"):
			code, body = http.StatusUnsupportedMediaType, `{"code": "wrong_type"}`
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}
}

// uploadSteps is each step of an expanded flow without what may differ: the
// comment, the step's name and its timeout.
func uploadSteps(expanded string) []string {
	expanded = regexp.MustCompile(`(?m)^ *(#|timeout = ).*\n`).ReplaceAllString(expanded, "")
	steps := regexp.MustCompile(`(?m)^ *step .*\n`).Split(expanded, -1)
	for i := range steps {
		steps[i] = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(steps[i]), "\n}"))
	}
	return steps[1:]
}

// SC-001 and SC-002: six requests of one endpoint, written as one
// request with five scenarios, are the same steps and send the same bytes,
// from a flow and one at a time.
func TestUploadScenariosMatchSeparateRequests(t *testing.T) {
	files := map[string]string{
		"fixtures/photo.png": "png", "fixtures/report.pdf": "pdf", "fixtures/note.txt": "txt",
	}
	flows := [2]string{}
	for side, name := range []string{"documents_before.art", "documents.art"} {
		src, err := os.ReadFile(filepath.Join("testdata", "item_scenarios", name))
		if err != nil {
			t.Fatal(err)
		}
		files["collections/"+name] = string(src)
		flow := "import \"../collections/" + name + "\"\n\nflow f {\n  var token = \"t\"\n  var folder_id = \"F1\"\n  var folder_name = \"Taxes\"\n"
		for i, u := range uploads {
			flow += fmt.Sprintf("  step s%d = documents.%s {}\n", i, u[side])
		}
		flows[side] = "scenarios/" + name
		files["flows/"+name] = flow + "}\n"
		files[flows[side]] = "flow \"../flows/" + name + "\"\n\nscenario all {}\n"
	}
	dir := writeTree(t, t.TempDir(), files)
	base, seen := uploadServer(t)
	t.Setenv("API_URL", base)

	var steps, sent [2][]string
	for side, f := range flows {
		out, stderr, err := runCLI(t, "expand", filepath.Join(dir, f))
		if err != nil {
			t.Fatalf("%v\n%s", err, stderr)
		}
		steps[side] = uploadSteps(out)
		if out, stderr, err := runCLI(t, "run", filepath.Join(dir, f)); err != nil {
			t.Fatalf("%v\n%s\n%s", err, out, stderr)
		}
		sent[side] = seen()
	}
	if len(steps[0]) != len(uploads) || len(sent[0]) != len(uploads) {
		t.Fatalf("%d steps, %d requests, want %d", len(steps[0]), len(sent[0]), len(uploads))
	}
	for i, u := range uploads {
		if steps[0][i] != steps[1][i] {
			t.Errorf("%s:\n%s\n\n%s:\n%s", u[0], steps[0][i], u[1], steps[1][i])
		}
		if sent[0][i] != sent[1][i] {
			t.Errorf("%s sent %s\n%s sent %s", u[0], sent[0][i], u[1], sent[1][i])
		}
		args := []string{"run", filepath.Join(dir, "collections", "documents.art"), "--item", "documents." + u[1],
			"--arg", "token=t", "--arg", "folder_id=F1", "--arg", "folder_name=Taxes"}
		if out, stderr, err := runCLI(t, args...); err != nil {
			t.Errorf("--item %s: %v\n%s\n%s", u[1], err, out, stderr)
		}
		if got := seen(); !slices.Equal(got, sent[0][i:i+1]) {
			t.Errorf("--item %s sent %v, want %s", u[1], got, sent[0][i])
		}
	}
}

// What a report and a trace withhold, the password of a db step's URL, they
// withhold when a scenario supplies the URL too.
func TestAScenariosDatabasePasswordIsWithheld(t *testing.T) {
	const password = "hunter2-of-the-other-db"
	t.Setenv("OTHER_DB", "postgres://ann:"+password+"@127.0.0.1:1/orders")
	dir := writeTree(t, t.TempDir(), map[string]string{"ops.art": `collection ops {
  query one {
    var orders_db = "postgres://127.0.0.1:1/orders"
    db orders_db { sql = "SELECT 1" }
    expect len(rows) == 1
    scenario other { orders_db = env("OTHER_DB") }
  }
}
`})
	traces := filepath.Join(dir, "traces")
	for _, ref := range []string{"ops.one.other", "ops"} {
		for _, report := range []string{"console", "json"} {
			out, stderr, err := runCLI(t, "run", filepath.Join(dir, "ops.art"), "--item", ref, "--trace", traces, "--report", report)
			if err == nil {
				t.Errorf("%s: want no database there", ref)
			}
			if strings.Contains(out+stderr, password) {
				t.Errorf("%s, %s report shows the password:\n%s%s", ref, report, out, stderr)
			}
		}
	}
	paths, err := filepath.Glob(filepath.Join(traces, "*other.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no traces, err = %v", err)
	}
	for _, p := range paths {
		b, err := os.ReadFile(p) //nolint:gosec // the test's own directory
		if err != nil {
			t.Fatal(err)
		}
		if got := string(b); strings.Contains(got, password) || !strings.Contains(got, "ann:***@") {
			t.Errorf("%s does not withhold the password:\n%s", filepath.Base(p), got)
		}
	}
}
