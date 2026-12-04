package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	agenthub "github.com/kishibashi3/agent-hub-sdk/go"
)

// HubOptions は hub への接続設定。
type HubOptions struct {
	URL, PAT, Participant, Tenant, DisplayName string
	PollInterval, ReconnectBackoff             time.Duration
}

// Serve は ctx が終わるまで inbox を処理する。session が壊れたら張り直す。
func (g *Gateway) Serve(ctx context.Context, opt HubOptions) {
	for ctx.Err() == nil {
		if err := g.session(ctx, opt); err != nil && ctx.Err() == nil {
			slog.Warn("hub session ended; reconnecting", "err", err, "backoff", opt.ReconnectBackoff)
			select {
			case <-ctx.Done():
			case <-time.After(opt.ReconnectBackoff):
			}
		}
	}
}

func (g *Gateway) session(ctx context.Context, opt HubOptions) error {
	client, err := agenthub.New(opt.URL, opt.PAT, opt.Participant, opt.Tenant, agenthub.WithClientName("github-gateway"))
	if err != nil {
		return err
	}
	if err := client.Initialize(ctx); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if _, err := client.Register(ctx, opt.DisplayName, "global"); err != nil {
		return fmt.Errorf("register: %w", err)
	}
	if err := client.StartSSE(ctx); err != nil {
		return fmt.Errorf("start SSE: %w", err)
	}
	defer client.StopSSE()
	push := make(chan struct{}, 1)
	client.OnInboxPush(func() {
		select {
		case push <- struct{}{}:
		default:
		}
	})
	if err := client.SubscribeInbox(ctx); err != nil {
		slog.Warn("subscribe inbox failed; polling only", "err", err)
	}
	slog.Info("listening", "handle", g.handle, "policy_sha", g.PolicySHA())

	tick := time.NewTicker(opt.PollInterval)
	defer tick.Stop()
	for {
		if err := g.drain(ctx, client); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-push:
		case <-tick.C:
		}
	}
}

type inbox interface {
	Hub
	GetMessages(ctx context.Context) ([]agenthub.Message, error)
}

// drain は未送の返信を送り、未読を順に処理する。
func (g *Gateway) drain(ctx context.Context, hub inbox) error {
	g.FlushReplies(ctx, hub)
	msgs, err := hub.GetMessages(ctx)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		if ctx.Err() != nil {
			return nil // 残りは未読のまま次の起動に回す
		}
		if err := g.Handle(ctx, hub, m); err != nil {
			return err
		}
	}
	return nil
}
