package llm

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

type ScriptedRound struct {
	Delay       time.Duration
	TextDeltas  []string
	OutputItems []ResponseItem
	Err         error
}

// FakeClient consumes scripts in request order. Configure its scripts before
// use and leave them unchanged while requests are running.
type FakeClient struct {
	Rounds            []ScriptedRound
	CurationResponses []string

	mu           sync.Mutex
	nextRound    int
	nextCuration int
	requests     []Request
}

var _ Client = (*FakeClient)(nil)

func NewFakeClient(rounds []ScriptedRound, curationResponses []string) *FakeClient {
	return &FakeClient{Rounds: rounds, CurationResponses: curationResponses}
}

func (c *FakeClient) StreamResponse(ctx context.Context, req Request) (<-chan StreamEvent, error) {
	round, err := c.takeRound(ctx, req)
	if err != nil {
		return nil, err
	}
	events := make(chan StreamEvent)
	go func() {
		defer close(events)
		if round.Delay > 0 {
			timer := time.NewTimer(round.Delay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return
			}
		}
		for _, text := range round.TextDeltas {
			if sendStreamEvent(ctx, events, StreamEvent{Kind: EventTextDelta, TextDelta: text}) != nil {
				return
			}
		}
		for _, output := range round.OutputItems {
			item := output.clone()
			if sendStreamEvent(ctx, events, StreamEvent{Kind: EventOutputItemDone, Item: &item}) != nil {
				return
			}
		}
		if round.Err != nil {
			_ = sendStreamEvent(ctx, events, StreamEvent{Kind: EventError, Err: round.Err})
			return
		}
		_ = sendStreamEvent(ctx, events, StreamEvent{Kind: EventCompleted, OutputItems: cloneItems(round.OutputItems)})
	}()
	return events, nil
}

func (c *FakeClient) takeRound(ctx context.Context, req Request) (ScriptedRound, error) {
	req = cloneRequest(req)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	if err := ctx.Err(); err != nil {
		return ScriptedRound{}, err
	}
	if c.nextRound == len(c.Rounds) {
		return ScriptedRound{}, errors.New("fake LLM: no scripted round remaining")
	}
	round := c.Rounds[c.nextRound]
	c.nextRound++
	return round, nil
}

func (c *FakeClient) CompleteJSON(ctx context.Context, _, _ string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.nextCuration == len(c.CurationResponses) {
		return "", errors.New("fake LLM: no scripted curation response remaining")
	}
	response := c.CurationResponses[c.nextCuration]
	c.nextCuration++
	return response, nil
}

func (c *FakeClient) Requests() []Request {
	c.mu.Lock()
	requests := slices.Clone(c.requests)
	c.mu.Unlock()
	for i, req := range requests {
		requests[i] = cloneRequest(req)
	}
	return requests
}

func cloneRequest(req Request) Request {
	req.Input = cloneItems(req.Input)
	req.Tools = slices.Clone(req.Tools)
	for i := range req.Tools {
		req.Tools[i].Parameters = bytes.Clone(req.Tools[i].Parameters)
	}
	return req
}

func cloneItems(items []ResponseItem) []ResponseItem {
	out := slices.Clone(items)
	for i := range out {
		out[i] = out[i].clone()
	}
	return out
}
