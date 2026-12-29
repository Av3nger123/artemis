package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"artemis/pkg/dsl/ast"
	"artemis/pkg/dsl/encode"
	"artemis/pkg/dsl/expand"
	"artemis/pkg/dsl/lower"
	"artemis/pkg/dsl/parser"
	"artemis/pkg/dsl/token"
	"artemis/pkg/executor"

	"github.com/spf13/cobra"
)

// The flags that run one collection item rather than a file's scenarios. A
// collection is never run on its own -- only scenarios run -- so a client that
// wants to send one request, the way an API client does, needed a flow and a
// scenario written for it. --item writes them.
const (
	itemFlag     = "item"
	argFlag      = "arg"
	argsFileFlag = "args"
	capturesFlag = "captures"
)

// itemRun is a run of one collection item, or of every item of one collection.
//
// Either may be a scenario of an item, or every one of them (itemFlow).
//
// It is a flow, `flow item { step <item> as "<ref>" = coll.item { <args> } }`,
// and a scenario file that runs it, `scenario <coll>_<item> as "<ref>" { }`,
// each in a file of its
// own, in memory, beside the collection file, as any flow and scenario file
// would be: a collection file holds only its collection. The collection's own
// imports resolve from where they always did, and every line of it keeps its
// number -- a diagnostic or a failed expect points at the file the person has
// open. The run is reported under the collection file's path. Nothing is
// written to disk.
type itemRun struct {
	file     string // the collection file, as the run reports it
	name     string // the in-memory scenario file's name, beside it
	src      string
	flowName string // the in-memory flow file's name, beside it
	flowSrc  string

	// missing is, by step id, the inputs a run of a whole collection found no
	// value for. Its step fails and the others run.
	missing map[string][]string
}

// loader reads the flow file from memory and every other file from disk.
func (r *itemRun) loader() expand.Loader { return itemLoader{name: r.flowName, src: r.flowSrc} }

type itemLoader struct{ name, src string }

func (l itemLoader) Load(from, p string) (string, string, error) {
	if name := filepath.Clean(filepath.Join(filepath.Dir(from), p)); name == filepath.Clean(l.name) {
		return name, l.src, nil
	}
	return expand.DirLoader().Load(from, p)
}

// itemCaptures is what --captures writes: every value a capture got, and which
// of them are secret. It is the one place a secret's value leaves the run, so
// it goes only to a file the caller named, readable by its owner alone. A
// report or a trace never holds it.
type itemCaptures struct {
	Values map[string]any `json:"values"`
	Secret []string       `json:"secret"`
}

// captureSink collects what an item run's captures got, for --captures.
type captureSink struct {
	path   string
	values map[string]any
	secret map[string]bool
}

// itemFromFlags answers nil when --item was not given, after refusing an --arg,
// --args or --captures that came without it.
func itemFromFlags(cmd *cobra.Command, path string) (*itemRun, *captureSink, error) {
	ref, _ := cmd.Flags().GetString(itemFlag)
	rawArgs, _ := cmd.Flags().GetStringArray(argFlag)
	argsFile, _ := cmd.Flags().GetString(argsFileFlag)
	capturesPath, _ := cmd.Flags().GetString(capturesFlag)
	if ref == "" {
		if len(rawArgs) > 0 || argsFile != "" || capturesPath != "" {
			return nil, nil, fmt.Errorf("--arg, --args and --captures go with --item")
		}
		return nil, nil, nil
	}
	if info, err := os.Stat(path); err != nil {
		return nil, nil, err
	} else if info.IsDir() {
		return nil, nil, fmt.Errorf("--item runs an item of a collection file; %s is a folder", path)
	}

	args := map[string]any{}
	if argsFile != "" {
		b, err := os.ReadFile(argsFile) //nolint:gosec // the path is the one the user named
		if err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(b, &args); err != nil {
			return nil, nil, fmt.Errorf("%s: --args takes a JSON object of parameter names to values: %w", argsFile, err)
		}
	}
	// After the file, so a --arg given on the command line wins over it.
	for _, raw := range rawArgs {
		name, value, ok := strings.Cut(raw, "=")
		if !ok || name == "" {
			return nil, nil, fmt.Errorf("--arg %q: write it as name=value", raw)
		}
		args[name] = value
	}

	src, err := os.ReadFile(path) //nolint:gosec // the path is the one the user named
	if err != nil {
		return nil, nil, err
	}
	tree, _ := parser.Parse(path, string(src))
	flow, missing, err := itemFlow(tree, ref, args)
	if err != nil {
		return nil, nil, err
	}
	base := filepath.Base(path)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	collName, _, _ := strings.Cut(ref, ".")
	run := &itemRun{
		file:     path,
		name:     filepath.Join(filepath.Dir(path), stem+".item.art"),
		src:      "flow " + encode.QuoteString(stem+".item.flow.art") + "\n\nscenario " + token.SnakeFrom(ref) + " as " + encode.QuoteString(ref) + " { }\n",
		flowName: filepath.Join(filepath.Dir(path), stem+".item.flow.art"),
		flowSrc:  "import " + encode.QuoteString(base) + " as " + collName + "\n\n" + flow,
		missing:  missing,
	}
	var sink *captureSink
	if capturesPath != "" {
		sink = &captureSink{path: capturesPath, values: map[string]any{}, secret: map[string]bool{}}
	}
	return run, sink, nil
}

// noValue is the var of a collection run's flow that stands in for an input
// nothing gave a value to, so that the flow still compiles. No step reads it:
// one that would is failed first (lower.Step.Missing).
const noValue = "artemis_no_value"

// itemFlow is the flow that runs ref: `docs.upload` is one step that calls the
// file's item upload, `docs.upload.text_file` one that calls that scenario of
// it, and `docs` a step for each item in the order they are written, each
// followed by one for each of its scenarios. The vars an item writes pass down
// as they do in any flow; a scenario's are renamed, by the step's own id, so
// that a variation never replaces a value the items below read.
// docs is only the name the flow imports the file as -- any name a step can
// call an item by -- and the steps, their vars and the report are named by
// it.
//
// Each step is passed the arguments its item has an input for. For a single
// item that is all of them, so a name it does not take is the checker's
// unknown-argument error, with its did-you-mean; a required input left out is
// the checker's error too. Both stop the run before anything is sent. In a
// run of the collection an item stands alone: a scenario's own value wins over
// an argument meant for every item, and an input with no value is returned, by
// step id, for that one step to fail on.
func itemFlow(tree *ast.File, ref string, args map[string]any) (string, map[string][]string, error) {
	if strings.Contains(ref, ".") && slices.Contains(strings.Split(ref, "."), "") {
		return "", nil, fmt.Errorf("--item %s: a name is missing beside a dot; write collection, collection.item or collection.item.scenario", ref)
	}
	collName, rest, _ := strings.Cut(ref, ".")
	itemName, scenName, _ := strings.Cut(rest, ".")
	if !parser.IsIdentName(collName) {
		return "", nil, fmt.Errorf("--item %s: before the dot is the name the run imports the file as, a name a use can read, like %s", ref, parser.IdentLike(collName))
	}
	var coll *ast.Collection
	for _, d := range tree.Scenarios {
		if c, ok := d.(*ast.Collection); ok {
			coll = c
			break
		}
	}
	if coll == nil {
		return "", nil, fmt.Errorf("the file holds no collection")
	}

	var items []*ast.RequestDecl
	var itemNames []string
	used := map[string]bool{} // step ids; an item's own comes before any scenario's
	for _, d := range coll.Items {
		x, ok := d.(*ast.RequestDecl)
		if !ok {
			continue
		}
		itemNames = append(itemNames, x.Name.Text)
		used[token.SnakeFrom(x.Name.Text)] = true
		if itemName == "" || x.Name.Text == itemName {
			items = append(items, x)
		}
	}
	if itemName != "" && len(items) == 0 {
		return "", nil, fmt.Errorf("%s has no item %s (it has: %s)", collName, itemName, listOrNone(itemNames))
	}
	whole := itemName == ""

	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	missing := map[string][]string{}
	written := map[string]bool{} // what the plain items above write
	reads := func(prefix string) bool {
		return slices.ContainsFunc(items, func(x *ast.RequestDecl) bool {
			return slices.ContainsFunc(x.Inputs, func(in *ast.VarDecl) bool { return strings.HasPrefix(in.Name.Value, prefix) })
		})
	}
	step := func(x *ast.RequestDecl, scen *ast.ItemScenario) {
		// The step's id is the item's; it reads its label, or else the
		// reference the run was asked for.
		id, call, labelled, as := token.SnakeFrom(x.Name.Text), collName+"."+x.Name.Text, x.Label.Text != "", ""
		set := map[string]bool{}
		if scen != nil {
			id = freeID(token.SnakeFrom(x.Name.Text+"_"+scen.Name.Text), used)
			call, labelled = call+"."+scen.Name.Text, scen.Label.Text != ""
			if whole {
				// Not the id where an input has a name that starts so: the
				// item with that input would read this scenario's output.
				prefix := id
				for reads(prefix + "_") {
					prefix += "_"
				}
				as = " as " + prefix
			}
			for _, l := range scen.Lines {
				if f, ok := l.(*ast.Field); ok && !token.IsOverride(f.Name.Value, f.Key != nil) {
					set[f.Name.Value] = true
				}
			}
		}
		label := " as " + encode.QuoteString(call)
		if labelled {
			label = ""
		}
		fmt.Fprintf(&b, "  step %s%s = %s%s {\n", id, label, call, as)
		if !whole {
			for _, k := range keys {
				fmt.Fprintf(&b, "    %s = %s\n", k, argLiteral(args[k]))
			}
			b.WriteString("  }\n")
			return
		}
		for _, in := range x.Inputs {
			name := in.Name.Value
			if in.Private.Text != "" || set[name] {
				continue
			}
			if v, ok := args[name]; ok {
				fmt.Fprintf(&b, "    %s = %s\n", name, argLiteral(v))
			} else if in.Value == nil && !written[name] {
				fmt.Fprintf(&b, "    %s = %s\n", name, noValue)
				missing[id] = append(missing[id], name)
			}
		}
		b.WriteString("  }\n")
	}
	for _, x := range items {
		if scenName == "" {
			step(x, nil)
		}
		for _, st := range x.Body {
			if c, ok := st.(*ast.Capture); ok {
				written[c.Name.Value] = true
			}
		}
		var names []string
		found := false
		for _, d := range x.Scenarios {
			s, ok := d.(*ast.ItemScenario)
			if !ok {
				continue
			}
			names = append(names, s.Name.Text)
			if whole || s.Name.Text == scenName {
				found = true
				step(x, s)
			}
		}
		if scenName != "" && !found {
			return "", nil, fmt.Errorf("%s.%s has no scenario %s (it has: %s)", collName, itemName, scenName, listOrNone(names))
		}
	}
	head := "flow item {\n"
	if len(missing) > 0 {
		head += "  private var " + noValue + " = null\n"
	}
	return head + b.String() + "}\n", missing, nil
}

// freeID is id, or id with the first number after it that no step has, and
// takes it.
func freeID(id string, used map[string]bool) string {
	free := id
	for n := 2; used[free]; n++ {
		free = fmt.Sprintf("%s_%d", id, n)
	}
	used[free] = true
	return free
}

// argLiteral writes a value as the literal that stands for it, so an argument
// is a value and never source: a string is quoted with every `${` escaped.
func argLiteral(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return encode.QuoteString(x)
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = argLiteral(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = encode.QuoteString(k) + ": " + argLiteral(x[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	// json.Unmarshal into any yields nothing else.
	return encode.QuoteString(fmt.Sprint(v))
}

func listOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// take records what one scenario's captures got. A capture is secret when a
// later step counts it among the secret bindings it can see -- a capture off a
// secret value is secret without saying so (ART-54).
func (c *captureSink) take(sc *lower.Scenario, scope executor.Scope) {
	if c == nil {
		return
	}
	vars := scope.Vars()
	for _, st := range sc.Steps {
		for _, name := range st.SecretNames() {
			c.secret[name] = true
		}
		for _, cp := range st.Captures {
			if v, ok := vars[cp.Name]; ok {
				c.values[cp.Name] = v
			}
		}
	}
}

// write puts the captures in the file --captures named, for its owner only.
func (c *captureSink) write() error {
	if c == nil {
		return nil
	}
	out := itemCaptures{Values: c.values, Secret: []string{}}
	for name := range c.values {
		if c.secret[name] {
			out.Secret = append(out.Secret, name)
		}
	}
	sort.Strings(out.Secret)
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("writing --captures: %w", err)
	}
	if err := os.WriteFile(c.path, append(b, '\n'), 0o600); err != nil {
		return err
	}
	// WriteFile keeps the mode of a file that was already there.
	return os.Chmod(c.path, 0o600)
}
