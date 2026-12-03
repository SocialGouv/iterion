package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/SocialGouv/iterion/pkg/queue"
	"github.com/SocialGouv/iterion/pkg/store"
)

// SubjectWarmFmt is a run's warm subject (ADR-183): core NATS request/reply,
// subscribed only by the runner that holds the run warm, for as long as it
// does.
const SubjectWarmFmt = "iterion.warm.%s" // %s = run_id

// ErrWarmNoHolder: no runner holds the run warm — the request found no
// responder. The caller resumes cold.
var ErrWarmNoHolder = errors.New("queue/nats: no runner holds this run warm")

// ErrWarmTimeout: the holder did not answer in time. The caller resumes cold;
// a continuation that did land meanwhile makes the cold claim lose its race.
var ErrWarmTimeout = errors.New("queue/nats: the warm holder did not answer in time")

// WarmRun sends cmd to the runner holding runID warm and waits for its reply,
// at most timeout. No holder answers ErrWarmNoHolder at once.
func (c *Conn) WarmRun(ctx context.Context, runID string, cmd queue.WarmCommand, admitted store.LeaseIdentity, timeout time.Duration) (queue.WarmReply, error) {
	if c == nil || c.nc == nil {
		return queue.WarmReply{}, fmt.Errorf("queue/nats: connection not initialised")
	}
	body, err := json.Marshal(cmd)
	if err != nil {
		return queue.WarmReply{}, fmt.Errorf("queue/nats: encode warm %s for %s: %w", cmd.Kind, runID, err)
	}
	headers := nats.Header{}
	stampAdmitted(headers, admitted)
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	msg, err := c.nc.RequestMsgWithContext(rctx, &nats.Msg{Subject: fmt.Sprintf(SubjectWarmFmt, runID), Data: body, Header: headers})
	if err != nil {
		switch {
		case errors.Is(err, nats.ErrNoResponders):
			return queue.WarmReply{}, ErrWarmNoHolder
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			return queue.WarmReply{}, ErrWarmTimeout
		}
		return queue.WarmReply{}, fmt.Errorf("queue/nats: warm %s for %s: %w", cmd.Kind, runID, err)
	}
	var reply queue.WarmReply
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return queue.WarmReply{}, fmt.Errorf("queue/nats: decode the warm reply for %s: %w", runID, err)
	}
	return reply, nil
}

// SubscribeWarm subscribes the holder of runID to its warm subject until ctx
// ends or the returned unsubscribe is called. handler may reply later, from
// any goroutine, through the func it is handed — once. A request stamped for
// another tenant or pool is refused, never handed over.
func (c *Conn) SubscribeWarm(ctx context.Context, runID string, admitted store.LeaseIdentity, handler func(cmd queue.WarmCommand, reply func(queue.WarmReply))) (func(), error) {
	if c == nil || c.nc == nil {
		return nil, fmt.Errorf("queue/nats: connection not initialised")
	}
	respond := func(m *nats.Msg) func(queue.WarmReply) {
		return func(r queue.WarmReply) {
			body, err := json.Marshal(r)
			if err == nil {
				err = m.Respond(body)
			}
			if err != nil && c.logger != nil {
				c.logger.Warn("queue/nats: warm reply for %s: %v", runID, err)
			}
		}
	}
	sub, err := c.nc.Subscribe(fmt.Sprintf(SubjectWarmFmt, runID), func(m *nats.Msg) {
		if err := verifyAdmitted(m, runID, admitted); err != nil {
			if c.logger != nil {
				c.logger.Error("%v — warm command refused", err)
			}
			respond(m)(queue.WarmReply{Outcome: queue.WarmRefused, Error: err.Error()})
			return
		}
		var cmd queue.WarmCommand
		if err := json.Unmarshal(m.Data, &cmd); err != nil {
			respond(m)(queue.WarmReply{Outcome: queue.WarmRefused, Error: "undecodable warm command: " + err.Error()})
			return
		}
		handler(cmd, respond(m))
	})
	if err != nil {
		return nil, fmt.Errorf("queue/nats: subscribe warm %s: %w", runID, err)
	}
	if err := c.nc.FlushTimeout(steerTimeout); err != nil {
		_ = sub.Unsubscribe()
		return nil, fmt.Errorf("queue/nats: subscribe warm %s flush: %w", runID, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = sub.Unsubscribe() })
	return func() {
		stop()
		if err := sub.Unsubscribe(); err != nil && !errors.Is(err, nats.ErrBadSubscription) && c.logger != nil {
			c.logger.Warn("queue/nats: unsubscribe warm %s: %v", runID, err)
		}
	}, nil
}
