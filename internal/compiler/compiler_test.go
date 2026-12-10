package compiler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"ruet_nightwatch/internal/model"
	"sync"
	"testing"
	"time"
)

type mockLLM struct {
	mu     sync.Mutex
	calls  []string
	reply  string
	err    error
	reply2 string
	err2   error
	delay  time.Duration
}

func (m *mockLLM) InteractJSON(ctx context.Context, modelOverride, systemInstruction, input string, schema any, maxOutputTokens int, thinkingLevel string) (string, error) {
	if m.delay > 0 {
		time.Sleep(m.delay)
	}
	m.mu.Lock()
	m.calls = append(m.calls, modelOverride)
	n := len(m.calls)
	m.mu.Unlock()
	if n == 1 {
		return m.reply, m.err
	}
	return m.reply2, m.err2
}

func TestCompileRuleSet_Night0GoldenR1AndR2(t *testing.T) {
	data, err := os.ReadFile("../../rulebook/Night_Watch_Night_0.json")
	if err != nil {
		t.Fatalf("read Night_Watch_Night_0.json: %v", err)
	}
	var night struct {
		Deliveries []struct {
			Event struct {
				Seq    int64 `json:"seq"`
				Type   string `json:"type"`
				Config *struct {
					Rules model.RawRuleSet `json:"rules"`
				} `json:"config"`
				Rules *model.RawRuleSet `json:"rules"`
			} `json:"event"`
		} `json:"deliveries"`
	}
	if err := json.Unmarshal(data, &night); err != nil {
		t.Fatalf("unmarshal Night_Watch_Night_0.json: %v", err)
	}

	llmMock := &mockLLM{}
	comp := NewCompiler(llmMock)

	// R-1 from seq 1 (SESSION_START)
	r1Raw := night.Deliveries[0].Event.Config.Rules
	r1Compiled, err := comp.CompileRuleSet(context.Background(), r1Raw)
	if err != nil {
		t.Fatalf("compile R-1 failed: %v", err)
	}
	if len(llmMock.calls) != 0 {
		t.Fatalf("expected 0 LLM calls for R-1, got %d", len(llmMock.calls))
	}
	if len(r1Compiled.Rules) != 1 || r1Compiled.Rules[0].ID != "R-ATO-02" {
		t.Fatalf("unexpected R-1 rules: %+v", r1Compiled.Rules)
	}

	// R-2 from seq 5 (RULES_UPDATE)
	var r2Raw model.RawRuleSet
	for _, d := range night.Deliveries {
		if d.Event.Type == "RULES_UPDATE" && d.Event.Rules != nil {
			r2Raw = *d.Event.Rules
			break
		}
	}
	r2Compiled, err := comp.CompileRuleSet(context.Background(), r2Raw)
	if err != nil {
		t.Fatalf("compile R-2 failed: %v", err)
	}
	if len(llmMock.calls) != 0 {
		t.Fatalf("expected 0 LLM calls for R-2, got %d", len(llmMock.calls))
	}
	if len(r2Compiled.Rules) != 2 {
		t.Fatalf("expected 2 rules in R-2, got %d", len(r2Compiled.Rules))
	}
	// R-ATO-02 in R-1 and R-2 must have identical ASTs
	if !reflect.DeepEqual(r1Compiled.Rules[0].When, r2Compiled.Rules[0].When) {
		t.Fatalf("R-ATO-02 AST mismatch between R-1 and R-2:\nR-1: %+v\nR-2: %+v", r1Compiled.Rules[0].When, r2Compiled.Rules[0].When)
	}
}

func TestCompileRuleSet_CacheAndLLMFallback(t *testing.T) {
	llmMock := &mockLLM{
		reply: `{"rules":[{"index":0,"when":{"all":[{"fact":"risk.score","op":"gte","value":80},{"fact":"f.out_count_45m","op":"lt","value":3}]},"then":{"decision":"HOLD","reason":"MULE_ACTIVITY","freeze":false},"stop":false}]}`,
	}
	comp := NewCompiler(llmMock)

	rs := model.RawRuleSet{
		Version: "V-LLM",
		Default: model.RuleDefault{Decision: "APPROVE", Reason: "NONE"},
		Rules: []model.RawRule{
			{
				ID:       "R-UNK-1",
				Priority: 10,
				Enabled:  true,
				Text:     "Hold for analysts as mule activity whenever the internal risk score reaches 80 and there are fewer than 3 outgoing payments in 45 minutes; keep checking the rest.",
			},
		},
	}

	compiled, err := comp.CompileRuleSet(context.Background(), rs)
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	if len(llmMock.calls) != 1 || llmMock.calls[0] != defaultPrimaryModel {
		t.Fatalf("expected 1 call to %s, got %v", defaultPrimaryModel, llmMock.calls)
	}
	if compiled.Rules[0].When.All[0].Fact != "risk.score" || compiled.Rules[0].When.All[1].Fact != "f.out_count_45m" {
		t.Fatalf("unexpected compiled unknown fact/window: %+v", compiled.Rules[0].When)
	}

	// Second compile of the same text must hit cache (still 1 LLM call).
	_, err = comp.CompileRuleSet(context.Background(), rs)
	if err != nil {
		t.Fatalf("second compile failed: %v", err)
	}
	if len(llmMock.calls) != 1 {
		t.Fatalf("expected cache hit with 1 total LLM call, got %d", len(llmMock.calls))
	}
}

func TestCompileRuleSet_FallbackModelAndInvalidAST(t *testing.T) {
	// Primary fails validation, fallback succeeds.
	llmMock := &mockLLM{
		reply:  `{"rules":[{"index":0,"when":{"fact":"x","op":"invalid_op","value":1},"then":{"decision":"HOLD","reason":"NONE","freeze":false},"stop":false}]}`,
		reply2: `{"rules":[{"index":0,"when":{"fact":"x","op":"eq","value":1},"then":{"decision":"HOLD","reason":"NONE","freeze":false},"stop":false}]}`,
	}
	comp := NewCompiler(llmMock)

	rs := model.RawRuleSet{
		Version: "V-FB",
		Default: model.RuleDefault{Decision: "APPROVE", Reason: "NONE"},
		Rules: []model.RawRule{
			{ID: "R-1", Priority: 1, Enabled: true, Text: "Unusual phrasing that hits LLM."},
		},
	}

	compiled, err := comp.CompileRuleSet(context.Background(), rs)
	if err != nil {
		t.Fatalf("expected fallback model to succeed, got %v", err)
	}
	if len(llmMock.calls) != 2 || llmMock.calls[0] != defaultPrimaryModel || llmMock.calls[1] != defaultFallbackModel {
		t.Fatalf("expected primary then fallback calls, got %v", llmMock.calls)
	}
	if compiled.Rules[0].When.Value != int64(1) {
		t.Fatalf("expected normalized int64(1), got %T(%v)", compiled.Rules[0].When.Value, compiled.Rules[0].When.Value)
	}

	// Both fail -> ErrCompilationFailed
	llmFail := &mockLLM{
		reply:  `not json`,
		reply2: `still not json`,
	}
	compFail := NewCompiler(llmFail)
	_, err = compFail.CompileRuleSet(context.Background(), rs)
	if !errors.Is(err, ErrCompilationFailed) {
		t.Fatalf("expected ErrCompilationFailed, got %v", err)
	}
}

func TestCompileRuleSet_BlankTextReturnsCompilationFailed(t *testing.T) {
	llmMock := &mockLLM{
		reply: `{"rules":[{"index":0,"when":{"all":[]},"then":{"decision":"APPROVE","reason":"NONE","freeze":false},"stop":false}]}`,
	}
	comp := NewCompiler(llmMock)

	rs := model.RawRuleSet{
		Version: "V-BLANK",
		Default: model.RuleDefault{Decision: "APPROVE", Reason: "NONE"},
		Rules: []model.RawRule{
			{ID: "R-EMPTY", Priority: 1, Enabled: true, Text: "   "},
		},
	}

	_, err := comp.CompileRuleSet(context.Background(), rs)
	if !errors.Is(err, ErrCompilationFailed) {
		t.Fatalf("expected ErrCompilationFailed for blank rule text, got %v", err)
	}
	if len(llmMock.calls) != 0 {
		t.Fatalf("expected 0 LLM calls for blank rule text, got %d", len(llmMock.calls))
	}
}

func TestCompileRuleSet_SingleflightDeduplicatesConcurrentCalls(t *testing.T) {
	llmMock := &mockLLM{
		reply: `{"rules":[{"index":0,"when":{"fact":"risk.score","op":"gte","value":50},"then":{"decision":"HOLD","reason":"MULE_ACTIVITY","freeze":false},"stop":true}]}`,
		delay: 30 * time.Millisecond,
	}
	comp := NewCompiler(llmMock)

	rs := model.RawRuleSet{
		Version: "V-SF",
		Default: model.RuleDefault{Decision: "APPROVE", Reason: "NONE"},
		Rules: []model.RawRule{
			{ID: "R-SF-1", Priority: 10, Enabled: true, Text: "Unusual rule text for concurrent singleflight deduplication."},
		},
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			compiled, err := comp.CompileRuleSet(context.Background(), rs)
			if err != nil {
				t.Errorf("concurrent compile failed: %v", err)
				return
			}
			if compiled.Rules[0].When.Fact != "risk.score" {
				t.Errorf("unexpected fact: %+v", compiled.Rules[0].When)
			}
		}()
	}
	wg.Wait()

	if len(llmMock.calls) != 1 {
		t.Fatalf("expected singleflight to deduplicate to 1 LLM call, got %d", len(llmMock.calls))
	}
}
