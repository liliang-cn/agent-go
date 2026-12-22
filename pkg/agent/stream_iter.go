package agent

import (
	"context"
	"errors"
	"iter"
	"strings"
)

// StreamIter runs a goal and yields text chunks as they arrive, propagating
// startup, runtime, and cancellation errors through the iterator's second value.
//
// Breaking out of the range loop early cancels the in-flight run cleanly:
//
//	for chunk, err := range svc.StreamIter(ctx, "Explain Go iterators") {
//		if err != nil {
//			return err
//		}
//		fmt.Print(chunk)
//	}
//
// Unlike [Service.Stream], errors are never swallowed, and [RunOption] values
// such as [WithSessionID] or [WithModel] can be passed directly.
func (s *Service) StreamIter(ctx context.Context, message string, opts ...RunOption) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		events, err := s.RunStreamWithOptions(runCtx, message, opts...)
		if err != nil {
			yield("", err)
			return
		}
		defer drainEvents(events)

		emittedPartial := false
		for evt := range events {
			if evt == nil {
				continue
			}
			switch evt.Type {
			case EventTypePartial:
				if evt.Content == "" {
					continue
				}
				emittedPartial = true
				if !yield(evt.Content, nil) {
					cancel()
					return
				}
			case EventTypeComplete:
				if !emittedPartial && evt.Content != "" {
					if !yield(evt.Content, nil) {
						cancel()
						return
					}
				}
			case EventTypeError:
				msg := strings.TrimSpace(evt.Content)
				if msg == "" {
					msg = "agent run failed"
				}
				yield("", errors.New(msg))
				return
			case EventTypeCancelled:
				err := ctx.Err()
				if err == nil {
					err = context.Canceled
				}
				yield("", err)
				return
			}
		}
	}
}

// RunStreamIter runs a goal and yields every runtime [Event] through a Go
// range-over-func iterator. Breaking out of the loop early cancels the run.
//
// Startup errors are yielded as (nil, err). Terminal [EventTypeError] events
// are yielded with both the event and a non-nil error so callers can either
// return immediately on err != nil or inspect evt.StopReason.
//
//	for evt, err := range svc.RunStreamIter(ctx, goal, agent.WithMaxTurns(5)) {
//		if err != nil {
//			return err
//		}
//		if evt.Type == agent.EventTypeToolCall {
//			fmt.Println("calling", evt.ToolName)
//		}
//	}
func (s *Service) RunStreamIter(ctx context.Context, goal string, opts ...RunOption) iter.Seq2[*Event, error] {
	return func(yield func(*Event, error) bool) {
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		events, err := s.RunStreamWithOptions(runCtx, goal, opts...)
		if err != nil {
			yield(nil, err)
			return
		}
		defer drainEvents(events)

		for evt := range events {
			if evt == nil {
				continue
			}
			if evt.Type == EventTypeError {
				msg := strings.TrimSpace(evt.Content)
				if msg == "" {
					msg = "agent run failed"
				}
				yield(evt, errors.New(msg))
				return
			}
			if !yield(evt, nil) {
				cancel()
				return
			}
		}
	}
}

func drainEvents(events <-chan *Event) {
	if events == nil {
		return
	}
	for range events {
	}
}
