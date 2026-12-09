//go:build mutation

package architecture_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mutant is one deliberate break and the test that must notice it.
type mutant struct {
	name     string // what the break is, for the report
	pkg      string // the package whose test must go red, e.g. "internal/model"
	source   string // the file to break, relative to the module root
	old, new string // the exact text to substitute
	mustFail string // the -run pattern of the test that must go red
}

var mutants = []mutant{
	{
		name:     "the drop notice reports the wrong code",
		pkg:      "internal/contract/event",
		source:   "internal/contract/event/sink.go",
		old:      "event.dropped",
		new:      "event.lost",
		mustFail: "TestADroppedEventIsReportedWithItsCount",
	},
	{
		name:     "truncation stops recognising two vendors",
		pkg:      "internal/model",
		source:   "internal/model/usage.go",
		old:      `case "length", "max_tokens", "incomplete":`,
		new:      `case "length":`,
		mustFail: "TestTruncationRecognisesEveryVendorsWord",
	},
	{
		name:     "a tool's report about the world stops reaching the model",
		pkg:      "internal/agent",
		source:   "internal/agent/execute.go",
		old:      "		case result.News != nil:",
		new:      "		case result.News == nil && false:",
		mustFail: "TestAToolReportingBadNewsStillSaysSomething",
	},
	{
		name:     "a turn runs one round instead of looping",
		pkg:      "internal/agent",
		source:   "internal/agent/controller.go",
		old:      "roundNum <= c.maxSteps; roundNum++ {",
		new:      "roundNum <= 1; roundNum++ {",
		mustFail: "TestATurnRunsTheToolAndGoesAroundAgain",
	},
	{
		name:     "results follow the finish order instead of the call order",
		pkg:      "internal/agent",
		source:   "internal/agent/execute.go",
		old:      "\twg.Wait()\n\treturn results",
		new:      "\twg.Wait()\n\tslices.Reverse(results)\n\treturn results",
		mustFail: "TestResultsKeepCallOrderWhateverTheFinishOrder",
	},
	{
		name:     "a spill file is rewritten every time",
		pkg:      "internal/tool",
		source:   "internal/tool/bound.go",
		old:      "if _, err := os.Stat(path); err == nil {",
		new:      "if _, err := os.Stat(path); err != nil && err == nil {",
		mustFail: "TestASpillIsNeverRewritten",
	},
	{
		name:     "a writer no longer breaks the run of reads",
		pkg:      "internal/agent",
		source:   "internal/agent/batch.go",
		old:      "\t\tflush()\n\t\tplan.Segments = append(plan.Segments, Segment{Calls: []provider.ToolCall{call}})\n\t}",
		new:      "\t\tplan.Segments = append(plan.Segments, Segment{Calls: []provider.ToolCall{call}})\n\t}",
		mustFail: "TestOnlyContiguousReadsAreGrouped",
	},
	{
		name:     "a synthetic message is inserted into the request",
		pkg:      "internal/agent",
		source:   "internal/agent/round.go",
		old:      "Messages: messages,",
		new:      "Messages: append(messages, provider.Message{Role: provider.RoleUser, Content: \"retry\"}),",
		mustFail: "TestARetryReplaysTheIdenticalRequest",
	},
	{
		name:     "the system prompt is left out of the request",
		pkg:      "internal/agent",
		source:   "internal/agent/round.go",
		old:      "messages = append([]provider.Message{{Role: provider.RoleSystem, Content: c.systemPrompt}}, messages...)",
		new:      "",
		mustFail: "TestTheSystemPromptLeadsEveryRequestUnchanged",
	},
	{
		name:     "the running turn reads the live policy instead of the one it froze",
		pkg:      "internal/agent",
		source:   "internal/agent/controller.go",
		old:      "policy.Block()",
		new:      "c.Policy().Block()",
		mustFail: "TestAPresetChangeCannotAlterTheTurnThatIsRunning",
	},
	{
		name:     "a second Ctrl-C asks a stopping turn again instead of quitting",
		pkg:      "internal/frontend/tui",
		source:   "internal/frontend/tui/tui.go",
		old:      "if m.animating && !m.stopping {",
		new:      "if m.animating {",
		mustFail: "TestASecondCtrlCQuitsATurnThatHasNotStopped",
	},
	{
		name:     "a model switch keeps the old model's effort",
		pkg:      "internal/agent",
		source:   "internal/agent/controller.go",
		old:      "c.policy.Effort = switched.Effort",
		new:      "_ = switched.Effort",
		mustFail: "TestSwitchModelBetweenTurns",
	},
	{
		name:     "the documented context window becomes a guess",
		pkg:      "internal/model",
		source:   "internal/model/resolve.go",
		old:      "DefaultContextWindow = 160000",
		new:      "DefaultContextWindow = 1",
		mustFail: "TestTheWindowFollowsTheDocumentedChain",
	},
}

// TestNoMutantSurvives ensures that each mutant causes the expected test to fail.
// It must not run in parallel because the mutations modify files on disk.
func TestNoMutantSurvives(t *testing.T) {
	for _, m := range mutants {
		t.Run(m.name, func(t *testing.T) {

			root := moduleRoot(t)
			path := filepath.Join(root, m.source)

			orig, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("failed to read source file: %v", err)
			}
			origStr := string(orig)

			if !strings.Contains(origStr, m.old) {
				t.Fatalf("mutant no longer applies: %q not found in %s", m.old, m.source)
			}

			mutated := strings.Replace(origStr, m.old, m.new, 1)

			t.Cleanup(func() {
				if err := os.WriteFile(path, orig, 0o644); err != nil {
					t.Errorf("failed to restore original file: %v", err)
				}
			})

			if err := os.WriteFile(path, []byte(mutated), 0o644); err != nil {
				t.Fatalf("failed to write mutated file: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, "go", "test", "-count=1", "-run", m.mustFail, "./"+m.pkg)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()

			if err == nil {
				// The output is the whole value of this message: what a reader needs is evidence that
				// the test ran and passed, rather than failed to run.
				t.Errorf("mutant survived: %s — %s still passes with the code broken:\n%s", m.name, m.mustFail, output)
			}

			if err := os.WriteFile(path, orig, 0o644); err != nil {
				t.Errorf("failed to restore original file after subtest: %v", err)
			}

			restored, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("failed to read restored file: %v", err)
			}

			if string(restored) != origStr {
				t.Errorf("restore did not preserve original bytes")
			}
		})
	}
}
