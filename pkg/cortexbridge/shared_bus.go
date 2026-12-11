package cortexbridge

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
)

// Finding is an immutable structured message exchanged between cooperating
// workflow nodes or specialist agents through a SharedFindingBus.
type Finding struct {
	Seq       int64          `json:"seq"`
	Topic     string         `json:"topic"`
	Sender    string         `json:"sender"`
	Payload   map[string]any `json:"payload,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

// HandoffRequest models a point-to-point Request-Grant handoff between two
// cooperating agents or workflow nodes.
type HandoffRequest struct {
	ID        string         `json:"id"`
	From      string         `json:"from"`
	To        string         `json:"to"`
	Topic     string         `json:"topic"`
	Payload   map[string]any `json:"payload,omitempty"`
	Answer    map[string]any `json:"answer,omitempty"`
	Granted   bool           `json:"granted"`
	CreatedAt time.Time      `json:"created_at"`
	GrantedAt time.Time      `json:"granted_at,omitempty"`
}

type busSubscription struct {
	topics map[string]bool // empty => wildcard (all topics)
	cursor int64
}

// SharedFindingBus provides thread-safe multi-agent coordination supporting
// Broadcast, topic-filtered Pub-Sub, Request-Grant handoffs, and causal
// cursor ordering (WaitCursor) so downstream readers observe upstream writes.
type SharedFindingBus struct {
	mu          sync.Mutex
	seq         int64
	findings    []Finding
	subs        map[string]*busSubscription
	handoffs    map[string]*HandoffRequest
	handoffSeq  int64
	notifyCh    chan struct{}
}

// NewSharedFindingBus creates a new in-process SharedFindingBus.
func NewSharedFindingBus() *SharedFindingBus {
	return &SharedFindingBus{
		subs:     map[string]*busSubscription{},
		handoffs: map[string]*HandoffRequest{},
		notifyCh: make(chan struct{}),
	}
}

// Cursor returns the latest monotonically increasing causal sequence number.
func (b *SharedFindingBus) Cursor() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}

// Publish appends a finding to the bus, increments the causal cursor, and
// wakes any WaitCursor waiters.
func (b *SharedFindingBus) Publish(sender, topic string, payload map[string]any) Finding {
	b.mu.Lock()
	b.seq++
	f := Finding{
		Seq:       b.seq,
		Topic:     strings.TrimSpace(topic),
		Sender:    strings.TrimSpace(sender),
		Payload:   cloneMap(payload),
		CreatedAt: time.Now().UTC(),
	}
	b.findings = append(b.findings, f)
	close(b.notifyCh)
	b.notifyCh = make(chan struct{})
	b.mu.Unlock()
	return f
}

// Subscribe registers agentID for topic-filtered pub/sub delivery. Passing no
// topics or "*" subscribes to all broadcast findings.
func (b *SharedFindingBus) Subscribe(agentID string, topics ...string) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	sub, ok := b.subs[agentID]
	if !ok {
		sub = &busSubscription{topics: map[string]bool{}}
		b.subs[agentID] = sub
	}
	if len(topics) == 0 {
		sub.topics = map[string]bool{}
		return
	}
	for _, t := range topics {
		t = strings.TrimSpace(t)
		if t == "*" {
			sub.topics = map[string]bool{}
			return
		}
		if t != "" {
			sub.topics[t] = true
		}
	}
}

// Poll returns all unread findings matching agentID's subscription since its
// last Poll call, advancing the subscriber's causal cursor.
func (b *SharedFindingBus) Poll(agentID string) []Finding {
	agentID = strings.TrimSpace(agentID)
	b.mu.Lock()
	defer b.mu.Unlock()
	sub, ok := b.subs[agentID]
	if !ok {
		sub = &busSubscription{topics: map[string]bool{}}
		b.subs[agentID] = sub
	}
	var out []Finding
	for _, f := range b.findings {
		if f.Seq <= sub.cursor {
			continue
		}
		if len(sub.topics) > 0 && !sub.topics[f.Topic] {
			continue
		}
		out = append(out, Finding{
			Seq:       f.Seq,
			Topic:     f.Topic,
			Sender:    f.Sender,
			Payload:   cloneMap(f.Payload),
			CreatedAt: f.CreatedAt,
		})
	}
	sub.cursor = b.seq
	return out
}

// Latest returns up to limit most recent findings for topic (or all topics
// when topic is "" or "*"), ordered from oldest to newest.
func (b *SharedFindingBus) Latest(topic string, limit int) []Finding {
	topic = strings.TrimSpace(topic)
	b.mu.Lock()
	defer b.mu.Unlock()
	var matched []Finding
	for _, f := range b.findings {
		if topic != "" && topic != "*" && f.Topic != topic {
			continue
		}
		matched = append(matched, Finding{
			Seq:       f.Seq,
			Topic:     f.Topic,
			Sender:    f.Sender,
			Payload:   cloneMap(f.Payload),
			CreatedAt: f.CreatedAt,
		})
	}
	if limit > 0 && len(matched) > limit {
		matched = matched[len(matched)-limit:]
	}
	return matched
}

// WaitCursor blocks until the bus causal cursor reaches at least minSeq or ctx
// is cancelled, guaranteeing read-after-write ordering across concurrent agents.
func (b *SharedFindingBus) WaitCursor(ctx context.Context, minSeq int64) error {
	for {
		b.mu.Lock()
		if b.seq >= minSeq {
			b.mu.Unlock()
			return nil
		}
		ch := b.notifyCh
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// RequestHandoff initiates a Request-Grant handoff from one agent to another
// and publishes a corresponding handoff notification on the bus.
func (b *SharedFindingBus) RequestHandoff(from, to, topic string, payload map[string]any) HandoffRequest {
	b.mu.Lock()
	b.handoffSeq++
	req := &HandoffRequest{
		ID:        fmt.Sprintf("handoff-%d", b.handoffSeq),
		From:      strings.TrimSpace(from),
		To:        strings.TrimSpace(to),
		Topic:     strings.TrimSpace(topic),
		Payload:   cloneMap(payload),
		CreatedAt: time.Now().UTC(),
	}
	b.handoffs[req.ID] = req
	cp := cloneHandoff(req)
	b.mu.Unlock()

	b.Publish(req.From, "handoff.request", map[string]any{
		"handoff_id": req.ID,
		"to":         req.To,
		"topic":      req.Topic,
	})
	return cp
}

// GrantHandoff fulfills a pending Request-Grant handoff with a structured
// answer and publishes a handoff.grant finding to wake downstream consumers.
func (b *SharedFindingBus) GrantHandoff(reqID string, answer map[string]any) error {
	b.mu.Lock()
	req, ok := b.handoffs[strings.TrimSpace(reqID)]
	if !ok {
		b.mu.Unlock()
		return fmt.Errorf("cortexbridge: handoff %q not found", reqID)
	}
	req.Answer = cloneMap(answer)
	req.Granted = true
	req.GrantedAt = time.Now().UTC()
	to := req.To
	from := req.From
	topic := req.Topic
	b.mu.Unlock()

	b.Publish(to, "handoff.grant", map[string]any{
		"handoff_id": reqID,
		"from":       from,
		"topic":      topic,
		"answer":     cloneMap(answer),
	})
	return nil
}

// PendingHandoffs returns all ungranted handoff requests addressed to toAgent.
func (b *SharedFindingBus) PendingHandoffs(toAgent string) []HandoffRequest {
	toAgent = strings.TrimSpace(toAgent)
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []HandoffRequest
	for _, req := range b.handoffs {
		if !req.Granted && (toAgent == "" || req.To == toAgent) {
			out = append(out, cloneHandoff(req))
		}
	}
	return out
}

// GetHandoff returns a copy of the handoff request by ID.
func (b *SharedFindingBus) GetHandoff(reqID string) (HandoffRequest, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	req, ok := b.handoffs[strings.TrimSpace(reqID)]
	if !ok {
		return HandoffRequest{}, false
	}
	return cloneHandoff(req), true
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

func cloneHandoff(req *HandoffRequest) HandoffRequest {
	return HandoffRequest{
		ID:        req.ID,
		From:      req.From,
		To:        req.To,
		Topic:     req.Topic,
		Payload:   cloneMap(req.Payload),
		Answer:    cloneMap(req.Answer),
		Granted:   req.Granted,
		CreatedAt: req.CreatedAt,
		GrantedAt: req.GrantedAt,
	}
}
