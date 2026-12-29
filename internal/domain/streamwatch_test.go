package domain

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestStreamKindsListsEveryKind reads the constants out of the source: a kind
// left out of StreamKinds is one `--kinds` refuses as a typo.
func TestStreamKindsListsEveryKind(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "streamevent.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Stream") {
					continue
				}
				kind, err := strconv.Unquote(vs.Values[i].(*ast.BasicLit).Value)
				if err != nil {
					t.Fatal(err)
				}
				declared = append(declared, kind)
			}
		}
	}
	listed := StreamKinds()
	slices.Sort(declared)
	slices.Sort(listed)
	if len(declared) == 0 || !slices.Equal(declared, listed) {
		t.Fatalf("StreamKinds() = %q\ndeclared     = %q", listed, declared)
	}
}

func TestStreamFilter(t *testing.T) {
	asks := StreamEvent{Kind: StreamAgentMode, Rendered: "agent=calm-pika mode=manual promote=auto"}
	idle := StreamEvent{Kind: StreamAgentMode, Rendered: "agent=calm-pika mode=auto"}
	unrendered := StreamEvent{Kind: StreamAgentMode, Fields: []StreamField{StreamStr("promote", "auto")}}
	kind := func(k string) StreamEvent { return StreamEvent{Kind: k} }
	for _, tc := range []struct {
		spec         string
		shown, holds []StreamEvent
	}{
		{"", []StreamEvent{asks, unrendered, kind(StreamEscalation), kind(StreamTaskMoved)}, []StreamEvent{idle}},
		{"*", []StreamEvent{asks, idle, kind(StreamEscalation)}, nil},
		{"agent.mode", []StreamEvent{asks, idle}, []StreamEvent{kind(StreamEscalation)}},
		{"escalation", []StreamEvent{kind(StreamEscalation)}, []StreamEvent{kind(StreamEscalationDismissed), asks}},
		{" escalation.* , task.*", []StreamEvent{kind(StreamEscalation), kind(StreamEscalationDismissed), kind(StreamTaskCreated)},
			[]StreamEvent{kind(StreamTaskSourceAdded), kind(StreamTaskListCreated), kind(StreamPauseOn)}},
	} {
		var f StreamFilter
		if tc.spec != "" {
			var err error
			if f, err = ParseStreamFilter(tc.spec); err != nil {
				t.Fatalf("ParseStreamFilter(%q): %v", tc.spec, err)
			}
		}
		for _, ev := range tc.shown {
			if !f.Shows(ev) {
				t.Errorf("filter %q hides %s %s", tc.spec, ev.Kind, ev.Rendered)
			}
		}
		for _, ev := range tc.holds {
			if f.Shows(ev) {
				t.Errorf("filter %q shows %s %s", tc.spec, ev.Kind, ev.Rendered)
			}
		}
	}
	// A typo must be an error: a filter that matches nothing is a watch that
	// never fires.
	for _, bad := range []string{"", " , ", "escalations", "escalation,taks.*", ".*", "task", "task*"} {
		if _, err := ParseStreamFilter(bad); err == nil {
			t.Errorf("ParseStreamFilter(%q) was accepted", bad)
		}
	}
}

func TestNextStreamWatch(t *testing.T) {
	for returns, want := range []StreamWatch{StreamWatchBackground, StreamWatchBackground, StreamWatchBackground,
		StreamWatchMonitor, StreamWatchMonitor} {
		if got := NextStreamWatch(returns); got != want {
			t.Errorf("NextStreamWatch(%d) = %s, want %s", returns, got, want)
		}
	}
}

func TestOrchestratorEnvIsForClaudeOnly(t *testing.T) {
	if got := OrchestratorEnv(OrchestratorAgentKind); len(got) != 1 {
		t.Errorf("OrchestratorEnv(claude) = %q", got)
	}
	if got := OrchestratorEnv(AgentTypeAgy); got != nil {
		t.Errorf("OrchestratorEnv(agy) = %q, want nothing", got)
	}
}
