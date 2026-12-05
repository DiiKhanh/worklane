package app

import (
	"context"

	contracts "github.com/duykhanh/worklane/pkg/contracts/otp"
	"github.com/duykhanh/worklane/pkg/templating"
)

// Config holds the follow-up topics plus template-rendering settings for the handler.
type Config struct {
	SentTopic   string
	FailedTopic string
	DLQTopic    string
	ExpiryText  string              // value substituted for {{expiry}}, e.g. "5 minutes"
	Fallback    map[string]Template // keyed by channel; used when no active DB template exists
}

// Deps bundles the ports the handler depends on. Senders is keyed by channel
// (e.g. "email", "sms"); Templates resolves the active template for (channel, locale).
type Deps struct {
	Senders   map[string]Sender
	Templates TemplateSource
	Repo      Repo
	Pub       Publisher
	Clock     Clock
}

// Handler is the async delivery use case: render, send, record, publish.
type Handler struct {
	d   Deps
	cfg Config
}

func NewHandler(d Deps, cfg Config) *Handler { return &Handler{d: d, cfg: cfg} }

// Handle records the provider outcome before publishing follow-up events. A retry
// after a follow-up publish failure resumes at notification with the saved outcome.
func (h *Handler) Handle(ctx context.Context, evt contracts.RequestedEvent) error {
	outcome, err := h.d.Repo.RecordDelivery(ctx, evt.RequestID, func() DeliveryLog {
		return h.deliver(ctx, evt)
	})
	if err != nil {
		return err
	}
	return h.d.Repo.NotifyDelivery(ctx, evt.RequestID, func() error {
		return h.notify(ctx, evt, outcome)
	})
}

func (h *Handler) deliver(ctx context.Context, evt contracts.RequestedEvent) DeliveryLog {
	result := DeliveryLog{RequestID: evt.RequestID, TenantID: evt.TenantID}
	sender, ok := h.d.Senders[evt.Channel]
	if !ok {
		result.Provider = "unknown"
		result.Status = contracts.StateFailed
		result.Error = "unsupported channel: " + evt.Channel
		return result
	}

	// A missing template or cache/DB failure falls back to the configured template.
	locale := evt.Locale
	if locale == "" {
		locale = "en"
	}
	tpl, found, err := h.d.Templates.Active(ctx, evt.Channel, locale)
	if err != nil || !found {
		tpl = h.cfg.Fallback[evt.Channel]
	}
	subject, body := templating.Render(tpl.Subject, tpl.Body,
		templating.Vars{Code: evt.Code, Expiry: h.cfg.ExpiryText})

	start := h.d.Clock.Now()
	_, sendErr := sender.Send(ctx, evt.Recipient, subject, body)
	result.Provider = sender.Name()
	result.LatencyMillis = h.d.Clock.Now().Sub(start).Milliseconds()
	result.Status = contracts.StateSent
	if sendErr != nil {
		result.Status = contracts.StateFailed
		result.Error = sendErr.Error()
	}
	return result
}

func (h *Handler) notify(ctx context.Context, evt contracts.RequestedEvent, outcome DeliveryLog) error {
	if outcome.Status == contracts.StateSent {
		return h.d.Pub.Publish(ctx, h.cfg.SentTopic, contracts.SentEvent{
			RequestID: evt.RequestID, TenantID: evt.TenantID, Recipient: evt.Recipient,
			Channel: evt.Channel, Provider: outcome.Provider,
		})
	}

	failed := contracts.FailedEvent{
		RequestID: evt.RequestID, TenantID: evt.TenantID, Recipient: evt.Recipient,
		Channel: evt.Channel, Provider: outcome.Provider, Error: outcome.Error,
	}
	if err := h.d.Pub.Publish(ctx, h.cfg.FailedTopic, failed); err != nil {
		return err
	}
	return h.d.Pub.Publish(ctx, h.cfg.DLQTopic, failed)
}
