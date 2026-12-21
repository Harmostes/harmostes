package agent

import (
	"context"
	"strings"
	"testing"
)

// emptySession is the #504 incident shape: every model call "succeeds"
// instantly with an empty response and ZERO tokens (the LiteLLM key-access
// 403 / unhealthy-upstream signature).
type emptySession struct{ calls int }

func (s *emptySession) Prompt(ctx context.Context, message, label string) (Event, int, Usage, TurnCapture, error) {
	s.calls++
	return Event{Type: "agent_end"}, 0, Usage{}, TurnCapture{AssistantMessageEnd: true}, nil
}
func (s *emptySession) Abort(ctx context.Context) error { return nil }

type passGate struct{}

func (passGate) Run(ctx context.Context) (bool, string, error) { return true, "ok", nil }

// The #504 guard: empty + zero-token turns fail LOUDLY, naming the model —
// never feed empty text to the gate loop and burn silent retries.
func TestTask_EmptyCompletionFailsLoudly(t *testing.T) {
	sess := &emptySession{}
	_, err := Task(context.Background(), sess, passGate{}, "do the task", 3, func(Event) {}, WithSessionMeta(SessionMeta{
		Workflow: "pr-review-rhesadox",
		RunID:    "run-1",
		Model:    "litellm/ali/anthropic/deepseek-v4.1-flash",
	}))
	if err == nil {
		t.Fatal("empty-completion run must fail loudly, got nil")
	}
	for _, want := range []string{"EMPTY completion", "litellm/ali/anthropic/deepseek-v4.1-flash"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
	if sess.calls != 1 { // MUTANT: accept empty silently
		t.Errorf("calls = %d, want 1 — the guard fires on the FIRST empty turn, no silent retries", sess.calls)
	}
}

// errorSession is the 2026-12-21 shape: the provider errored (403/400) and pi
// recorded stopReason=error + errorMessage on the assistant message_end —
// zero tokens, empty content. The guard must name the provider's error, not
// only the generic hint.
type errorSession struct{}

func (errorSession) Prompt(ctx context.Context, message, label string) (Event, int, Usage, TurnCapture, error) {
	return Event{Type: "agent_end"}, 0, Usage{}, TurnCapture{
		AssistantMessageEnd: true,
		AssistantError:      "403: The requested model is not available for this API key",
	}, nil
}
func (errorSession) Abort(ctx context.Context) error { return nil }

func TestTask_EmptyCompletionNamesProviderError(t *testing.T) {
	_, err := Task(context.Background(), errorSession{}, passGate{}, "do the task", 3, func(Event) {}, WithSessionMeta(SessionMeta{
		Workflow: "pr-review-harmostes",
		RunID:    "run-2",
		Model:    "litellm/zai/anthropic/glm-5.4",
	}))
	if err == nil {
		t.Fatal("empty-completion run must fail loudly, got nil")
	}
	for _, want := range []string{
		"EMPTY completion",
		"litellm/zai/anthropic/glm-5.4",
		"provider error: 403: The requested model is not available for this API key",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}
