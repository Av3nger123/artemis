package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// docsColl is three requests: signing in, one that needs the token it writes,
// and one that needs a key nothing writes. The upload's scenarios write a
// document_id of their own.
const docsColl = `collection docs {
  request login {
    var base
    var user = "ann"
    get "${base}/login/${user}"
    expect status == 200
    var token = body.token
  }

  request upload as "Upload" {
    var base
    var token
    var path = "good"
    get "${base}/upload/${path}" { header "Authorization" = token }
    expect status == 200
    var document_id = body.document_id

    scenario refused as "Refused" {
      path = "bad"
      drop expects
      expect status == 415
    }
    scenario other {
      path = "other"
    }
  }

  request upload_refused {
    var base
    var document_id
    get "${base}/read/${document_id}"
    expect status == 200
  }
}
`

// docsServer answers docsColl, and records every path it is asked for.
func docsServer(t *testing.T) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		seen = append(seen, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/bad") {
			w.WriteHeader(http.StatusUnsupportedMediaType)
		}
		if strings.HasSuffix(r.URL.Path, "/nobody") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`{"token": "t", "document_id": "id-of-` + filepath.Base(r.URL.Path) + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// itemStep is one step of an item run's report.
type itemStep struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

// runItem runs ref of src and returns the steps of its report.
func runItem(t *testing.T, src, ref string, args ...string) ([]itemStep, error) {
	t.Helper()
	dir := writeTree(t, t.TempDir(), map[string]string{"docs.art": src})
	out, stderr, err := runCLI(t, append([]string{"run", filepath.Join(dir, "docs.art"), "--item", ref, "--report", "json"}, args...)...)
	var rep struct {
		Scenarios []struct {
			Steps []itemStep `json:"steps"`
		} `json:"scenarios"`
	}
	if jerr := json.Unmarshal([]byte(out), &rep); jerr != nil || len(rep.Scenarios) != 1 {
		t.Fatalf("no report: %v\n%s\n%s", jerr, out, stderr)
	}
	return rep.Scenarios[0].Steps, err
}

func statuses(steps []itemStep) string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Name+" "+s.Status)
	}
	return strings.Join(out, ", ")
}

func TestRunOneScenarioOfARequest(t *testing.T) {
	base, seen := docsServer(t)
	steps, err := runItem(t, docsColl, "docs.upload.refused", "--arg", "base="+base, "--arg", "token=t")
	if err != nil || statuses(steps) != "Refused pass" {
		t.Errorf("steps = %s, err = %v", statuses(steps), err)
	}
	if got := seen(); !slices.Equal(got, []string{"/upload/bad"}) {
		t.Errorf("sent %v", got)
	}
	// Sent by name, it takes the caller's value over its own.
	if _, err := runItem(t, docsColl, "docs.upload.other", "--arg", "base="+base, "--arg", "token=t", "--arg", "path=mine"); err != nil {
		t.Error(err)
	}
	if got := seen(); got[len(got)-1] != "/upload/mine" {
		t.Errorf("sent %v, want the caller's path last", got)
	}
}

func TestRunARequestLeavesItsScenariosOut(t *testing.T) {
	base, seen := docsServer(t)
	steps, err := runItem(t, docsColl, "docs.upload", "--arg", "base="+base, "--arg", "token=t")
	if err != nil || statuses(steps) != "Upload pass" || len(seen()) != 1 {
		t.Errorf("steps = %s, sent %v, err = %v", statuses(steps), seen(), err)
	}
}

func TestAScenarioSentAloneStillNeedsItsInputs(t *testing.T) {
	base, seen := docsServer(t)
	dir := writeTree(t, t.TempDir(), map[string]string{"docs.art": docsColl})
	_, stderr, err := runCLI(t, "run", filepath.Join(dir, "docs.art"), "--item", "docs.upload.refused", "--arg", "base="+base)
	if err == nil || !strings.Contains(stderr, "docs.upload.refused needs token") || len(seen()) != 0 {
		t.Errorf("err = %v, sent %v\n%s", err, seen(), stderr)
	}
}

func TestAScenarioThatIsNotThere(t *testing.T) {
	dir := writeTree(t, t.TempDir(), map[string]string{"docs.art": docsColl})
	for ref, want := range map[string]string{
		"docs.upload.zzz": "docs.upload has no scenario zzz (it has: refused, other)",
		"docs.login.zzz":  "docs.login has no scenario zzz (it has: none)",
	} {
		_, _, err := runCLI(t, "run", filepath.Join(dir, "docs.art"), "--item", ref)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %s", ref, err, want)
		}
	}
}

// A dot too many is a typo, not a wider run: read as the whole collection, it
// would send requests nobody asked for.
func TestAnItemReferenceWithAnEmptyPartSendsNothing(t *testing.T) {
	base, seen := docsServer(t)
	dir := writeTree(t, t.TempDir(), map[string]string{"docs.art": docsColl})
	for _, ref := range []string{"docs..refused", "docs.", "docs.upload.", "docs.."} {
		_, _, err := runCLI(t, "run", filepath.Join(dir, "docs.art"), "--item", ref, "--arg", "base="+base, "--arg", "token=t")
		if err == nil || !strings.Contains(err.Error(), "a name is missing beside a dot") {
			t.Errorf("%s: err = %v", ref, err)
		}
	}
	if got := seen(); len(got) != 0 {
		t.Errorf("sent %v", got)
	}
}

// Each request in the order written, each followed by its scenarios. Neither
// a scenario's document_id nor a step id like another request's reaches or
// replaces that request: upload_refused reads what the plain upload wrote.
func TestRunACollectionWithItsScenarios(t *testing.T) {
	base, seen := docsServer(t)
	// path is meant for every item, and a scenario that sets it keeps its own.
	steps, err := runItem(t, docsColl, "docs", "--arg", "base="+base, "--arg", "path=mine")
	if err != nil {
		t.Error(err)
	}
	if got, want := statuses(steps), "docs.login pass, Upload pass, Refused pass, docs.upload.other pass, docs.upload_refused pass"; got != want {
		t.Errorf("steps = %s\nwant    %s", got, want)
	}
	want := []string{"/login/ann", "/upload/mine", "/upload/bad", "/upload/other", "/read/id-of-mine"}
	if got := seen(); !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
}

// SC-003: of three requests only the second lacks its token.
func TestAnItemWithNoTokenFailsAlone(t *testing.T) {
	src := `collection docs {
  request a {
    var base
    get "${base}/a"
    expect status == 200
  }
  request b {
    var base
    var token
    get "${base}/b" { header "Authorization" = "Bearer ${token}" }
    expect status == 200
    var made = body.document_id
    scenario s { token = "own" }
    scenario u {}
  }
  request c {
    var base
    get "${base}/c"
    expect status == 200
  }
}
`
	base, seen := docsServer(t)
	steps, err := runItem(t, src, "docs", "--arg", "base="+base)
	if err == nil {
		t.Error("want the run to fail")
	}
	if got, want := statuses(steps), "docs.a pass, docs.b error, docs.b.s pass, docs.b.u error, docs.c pass"; got != want {
		t.Errorf("steps = %s\nwant    %s", got, want)
	}
	if got := steps[1].Error; got != "needs token" {
		t.Errorf("error = %q, want needs token", got)
	}
	if got := seen(); !slices.Equal(got, []string{"/a", "/b", "/c"}) {
		t.Errorf("sent %v, want nothing for the failed items", got)
	}
}

// An input may be named as a scenario's renamed output would be.
func TestAScenariosOutputReachesNoLaterInput(t *testing.T) {
	src := `collection docs {
  request login {
    var base
    get "${base}/login"
    expect status == 200
    scenario admin { var token = body.token }
  }
  request report {
    var base
    var login_admin_token = "none"
    get "${base}/report/${login_admin_token}"
    expect status == 200
  }
}
`
	base, seen := docsServer(t)
	if _, err := runItem(t, src, "docs", "--arg", "base="+base); err != nil {
		t.Error(err)
	}
	if got := seen(); !slices.Equal(got, []string{"/login", "/login", "/report/none"}) {
		t.Errorf("sent %v", got)
	}
}

func TestAFailedLoginFailsWhatNeedsItsToken(t *testing.T) {
	src := docsColl[:strings.LastIndex(docsColl, "}")] + "  request ping {\n    var base\n    get \"${base}/ping\"\n    expect status == 200\n  }\n}\n"
	base, seen := docsServer(t)
	steps, err := runItem(t, src, "docs", "--arg", "base="+base, "--arg", "user=nobody")
	if err == nil {
		t.Error("want the run to fail")
	}
	for i, s := range steps {
		if want := i == len(steps)-1; (s.Status == "pass") != want {
			t.Errorf("%s is %s: %s", s.Name, s.Status, s.Error)
		}
	}
	if got := seen(); !slices.Equal(got, []string{"/login/nobody", "/ping"}) {
		t.Errorf("sent %v", got)
	}
}

// A --arg is a value, never source, in a scenario as in a request.
func TestAScenariosArgumentIsSentAsWritten(t *testing.T) {
	base, seen := docsServer(t)
	if _, err := runItem(t, docsColl, "docs.upload.other", "--arg", "base="+base, "--arg", "token=t", "--arg", "path=${token}"); err != nil {
		t.Error(err)
	}
	if got := seen(); len(got) != 1 || got[0] != "/upload/${token}" {
		t.Errorf("sent %v", got)
	}
}
