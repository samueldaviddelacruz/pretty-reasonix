package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/httpclient"
	"pretty-reasonix/internal/session"
)

// ErrEmptyRequest reports a round with nothing to send.
var ErrEmptyRequest = errors.New("the request would carry no messages")

// Round is one request to the model and everything it produced.
type Round struct {
	// Text and Reasoning are what arrived, joined in the order it arrived.
	Text      string
	Reasoning string
	// Calls are the complete tool calls. The contract has no fragment kinds, so a call in this slice is
	// whole by construction rather than by a check here.
	Calls []provider.ToolCall
	// Usage is the last accounting the vendor sent, or zero when it sent none.
	Usage provider.Usage
	// Committed is the transcript entry the round added, when it added one.
	Committed string
}

// Round runs one model round: build the request once, stream it, fold the answer into the transcript.
// roundNum is the 1-based round within the turn, and is what the transcript entry's id carries so that
// two rounds of one turn never share an id.
//
// The request is built once and reused for a retry, which is the session's first criterion stated as
// code. Rebuilding on retry would let the retry answer a different question — a transcript that grew, a
// tool list that changed, or a map iterated in another order — and the model would have no way to say so.
//
// The policy is an argument, not something the round looks up: a turn freezes its policy when it starts, and
// every round of it runs under that copy. Reading the controller's live policy here meant a SetPolicy during
// round 1's tools changed round 2's temperature, effort and output cap, while the policy block the model had
// already read still described the old ones.
func (c *Controller) Round(ctx context.Context, turnID string, policy Policy, roundNum int) (Round, error) {
	if ctx == nil {
		return Round{}, errors.New("a round needs a context")
	}

	request, err := c.buildRequest(policy)
	if err != nil {
		return Round{}, err
	}
	// The frozen form, kept for the digest and for a retry. Nothing may be added to it between attempts:
	// a synthetic message inserted on a retry is the same failure as a rebuild, one step quieter.
	digest, err := digestOf(request)
	if err != nil {
		return Round{}, err
	}

	// One item id for the whole round: every delta and the commit carry it, so a frontend can match them.
	// The retry reuses it, because a replayed stream is the same round, not a new one.
	itemID := nextItemID()

	var round Round
	for attempt := 1; ; attempt++ {
		round, err = c.stream(ctx, turnID, request, digest, itemID)
		if err == nil {
			break
		}
		// A mid-stream cut may be replayed exactly once, and with the identical request. Anything else,
		// or a second cut, or a caller who has gone away, ends the turn with the error.
		_, cut := errors.AsType[*httpclient.StreamInterruptedError](err)
		if !cut || attempt >= 2 || ctx.Err() != nil {
			return round, err
		}
	}

	round.Committed = c.commit(turnID, round, itemID, roundNum)
	return round, nil
}

// buildRequest assembles the request from the transcript as it stands.
func (c *Controller) buildRequest(policy Policy) (provider.Request, error) {
	messages := c.transcript.Fold()
	if len(messages) == 0 {
		return provider.Request{}, ErrEmptyRequest
	}
	messages = append([]provider.Message{{Role: provider.RoleSystem, Content: c.systemPrompt}}, messages...)
	return provider.Request{
		Messages: messages,
		Tools:    c.schemas,
		// Temperature travels in the policy because it is a per-turn posture, not a provider fact: a
		// turn that asks for the most predictable answer and one that asks for variety run the same
		// endpoint.
		Temperature: policy.Temperature,
		MaxTokens:   policy.Model.MaxOutputTokens,
		Effort:      policy.Effort,
	}, nil
}

// stream sends the frozen request and folds what comes back, emitting deltas as they arrive so a
// frontend can render a token before the answer is finished.
func (c *Controller) stream(ctx context.Context, turnID string, request provider.Request, digest string, itemID string) (Round, error) {
	chunks, err := c.provider.Stream(ctx, request)
	if err != nil {
		return Round{}, err
	}

	var round Round
	for chunk := range chunks {
		if ctx.Err() != nil {
			return round, ctx.Err()
		}
		switch part := chunk.(type) {
		case provider.TextChunk:
			round.Text += part.Text
			c.sink.Emit(event.TextDelta{TurnID: turnID, ItemID: itemID, Text: part.Text})
		case provider.ReasoningChunk:
			round.Reasoning += part.Text
			c.sink.Emit(event.ReasoningDelta{TurnID: turnID, ItemID: itemID, Text: part.Text})
		case provider.ToolCallChunk:
			// No nil check, because a variant that exists is populated. That is the whole reason for
			// splitting the type rather than tagging a struct.
			round.Calls = append(round.Calls, part.Call)
		case provider.UsageChunk:
			round.Usage = part.Usage
		case provider.DoneChunk:
			// A normal ending. The round is finished, not failed, and collecting continues only so that
			// anything the vendor sent after its marker is not silently dropped.
		case provider.ErrorChunk:
			// The partial round travels with the error: what arrived before the failure is exactly what a
			// recovery record needs to describe.
			return round, fmt.Errorf("%w (request %s)", part.Err, digest)
		}
	}
	// Checked after the loop as well as inside it: a provider whose channel closes when the context is
	// cancelled ends the loop normally, and a cancelled turn that reports nil would be recorded as a
	// finished one.
	if err := ctx.Err(); err != nil {
		return round, err
	}
	return round, nil
}

// Progress describes what this round had done when it stopped.
//
// A round that returned an error carries no result, so the recovery record has to describe what it managed
// from the fields it filled before it failed. That is the difference between "the turn was interrupted" and
// "the turn was interrupted after it had collected two calls to read_file".
func (r Round) Progress() []string {
	steps := make([]string, 0, 2+len(r.Calls))
	if r.Text != "" {
		steps = append(steps, fmt.Sprintf("received %d bytes of answer", len(r.Text)))
	}
	if r.Reasoning != "" {
		steps = append(steps, "the model was reasoning")
	}
	for _, call := range r.Calls {
		steps = append(steps, "collected a call to "+call.Name)
	}
	return steps
}

// commit records the round in the transcript and reports it.
//
// An empty answer is not recorded: a model that said nothing and called nothing produced nothing, and an
// empty assistant turn in the record would be a row the UI renders and the next request re-sends for no
// reason.
func (c *Controller) commit(turnID string, round Round, itemID string, roundNum int) string {
	if round.Text == "" && round.Reasoning == "" && len(round.Calls) == 0 {
		if round.Usage != (provider.Usage{}) {
			c.sink.Emit(event.UsageReported{TurnID: turnID, Usage: round.Usage})
		}
		return ""
	}
	// The entry carries the round so that two rounds of one turn cannot share an id; the event keeps the item id.
	committedID := fmt.Sprintf("%s/r%d/assistant", turnID, roundNum)
	c.record(session.Message{
		ID:        committedID,
		Role:      provider.RoleAssistant,
		Content:   round.Text,
		ToolCalls: round.Calls,
	})
	c.sink.Emit(event.MessageCommitted{TurnID: turnID, ItemID: itemID, Message: provider.Message{
		Role:      provider.RoleAssistant,
		Content:   round.Text,
		ToolCalls: round.Calls,
	}})
	if round.Usage != (provider.Usage{}) {
		c.sink.Emit(event.UsageReported{TurnID: turnID, Usage: round.Usage})
	}
	return committedID
}

// digestOf renders a request's identity, so a retry can be shown to have sent the same thing rather than
// merely to have been built from the same code.
func digestOf(request provider.Request) (string, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return "", fmt.Errorf("encoding the request: %w", err)
	}
	// FNV-1a over the encoded bytes: this is an identity check between two attempts in one process, not
	// a signature, and a cryptographic hash would suggest a guarantee it is not making.
	var hash uint64 = 14695981039346656037
	for _, b := range body {
		hash ^= uint64(b)
		hash *= 1099511628211
	}
	return fmt.Sprintf("%016x", hash), nil
}

// nextItemID names one assistant item. Monotonic per process, because an in-memory transcript only needs
// order; it is not a transcript id and does not appear in one.
var (
	itemIDMu  sync.Mutex
	itemIDSeq uint64
)

func nextItemID() string {
	itemIDMu.Lock()
	defer itemIDMu.Unlock()
	itemIDSeq++
	return fmt.Sprintf("item-%04d", itemIDSeq)
}
