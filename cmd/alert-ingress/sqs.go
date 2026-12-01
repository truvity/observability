package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

// sqsAPI is the part of the SQS client the consumer uses; a fake stands in
// for it in tests.
type sqsAPI interface {
	ReceiveMessage(ctx context.Context, in *sqs.ReceiveMessageInput, opts ...func(*sqs.Options)) (*sqs.ReceiveMessageOutput, error)
	DeleteMessage(ctx context.Context, in *sqs.DeleteMessageInput, opts ...func(*sqs.Options)) (*sqs.DeleteMessageOutput, error)
	ChangeMessageVisibility(ctx context.Context, in *sqs.ChangeMessageVisibilityInput, opts ...func(*sqs.Options)) (*sqs.ChangeMessageVisibilityOutput, error)
}

// NewSQSClient builds the client from the default AWS credential chain
// (pod identity, IRSA, environment). There is deliberately no way to hand
// it a key.
func NewSQSClient(ctx context.Context, region string) (*sqs.Client, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("loading AWS configuration: %w", err)
	}

	return sqs.NewFromConfig(cfg), nil
}

// SQSConsumer is the queue input. Each message is the SNS notification
// envelope (raw message delivery off), and goes through Server.Handle, the
// same pipeline the webhook uses. A message is deleted only once it is
// finished with: delivered to Alertmanager, ignored on purpose, or
// rejected as unprocessable. When Alertmanager does not accept the alert
// the message stays and returns after the visibility timeout; the queue's
// redrive policy, not this service, decides when it goes to the
// dead-letter queue.
type SQSConsumer struct {
	Client  sqsAPI
	Config  SQSConfig
	Server  *Server
	Metrics *Metrics
	Logger  *slog.Logger
	// ErrorBackoff is how long a worker waits after a failed receive.
	ErrorBackoff time.Duration
	// Now is the clock for message age; time.Now when nil.
	Now func() time.Time
	// HeartbeatInterval is how often outstanding messages are extended;
	// half the visibility timeout when zero.
	HeartbeatInterval time.Duration
}

// Run polls until ctx is cancelled, with Config.Concurrency workers.
func (c *SQSConsumer) Run(ctx context.Context) {
	var wg sync.WaitGroup

	for range c.Config.Concurrency {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for ctx.Err() == nil {
				if err := c.PollOnce(ctx); err != nil && ctx.Err() == nil {
					c.sleep(ctx, c.ErrorBackoff)
				}
			}
		}()
	}

	wg.Wait()
}

func (c *SQSConsumer) sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// PollOnce makes one ReceiveMessage call and handles what it returns. The
// error is the receive error, already counted and logged.
func (c *SQSConsumer) PollOnce(ctx context.Context) error {
	out, err := c.Client.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
		QueueUrl:            aws.String(c.Config.QueueURL),
		MaxNumberOfMessages: int32(c.Config.MaxMessages),
		WaitTimeSeconds:     int32(c.Config.WaitTimeSeconds),
		VisibilityTimeout:   int32(c.Config.VisibilityTimeoutSeconds),
		MessageSystemAttributeNames: []types.MessageSystemAttributeName{
			types.MessageSystemAttributeNameSentTimestamp,
			types.MessageSystemAttributeNameApproximateFirstReceiveTimestamp,
		},
	})
	if err != nil {
		if ctx.Err() == nil {
			c.Metrics.SQSReceiveErrors.Inc()
			c.Logger.Error("receiving from the queue", "error", err)
		}

		return err
	}

	c.Metrics.SQSOldestAge.Set(c.oldestAge(out.Messages))

	hb := c.startHeartbeat(ctx, out.Messages)
	defer hb.stop()

	for _, m := range out.Messages {
		c.Metrics.SQSReceived.Inc()
		c.handle(ctx, m, hb)
		// Deleted, or kept on purpose (failed, rejected): either way this
		// message is no longer ours to hold.
		hb.finish(m)
	}

	return nil
}

// oldestAge is the age in seconds of the oldest message, by SentTimestamp
// (the first-receive time when that is missing); 0 for an empty batch.
func (c *SQSConsumer) oldestAge(msgs []types.Message) float64 {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}

	oldest := 0.0

	for _, m := range msgs {
		ms, ok := m.Attributes[string(types.MessageSystemAttributeNameSentTimestamp)]
		if !ok {
			ms, ok = m.Attributes[string(types.MessageSystemAttributeNameApproximateFirstReceiveTimestamp)]
		}

		if !ok {
			continue
		}

		v, err := strconv.ParseInt(ms, 10, 64)
		if err != nil {
			continue
		}

		if age := now().Sub(time.UnixMilli(v)).Seconds(); age > oldest {
			oldest = age
		}
	}

	return oldest
}

func (c *SQSConsumer) handle(ctx context.Context, m types.Message, hb *visibilityHeartbeat) {
	id := aws.ToString(m.MessageId)

	var env Envelope

	if m.Body == nil {
		c.reject(ctx, m, hb, "", ReasonMalformed, "message has no body")
		return
	}

	if err := json.Unmarshal([]byte(*m.Body), &env); err != nil {
		// The decoder's message can quote body bytes; log only the kind.
		c.reject(ctx, m, hb, "", ReasonMalformed, "body is not an SNS notification envelope")
		return
	}

	// A SubscriptionConfirmation is followed only when enabled; Handle
	// verifies the signature and the allow-list first and then confirms
	// through Verifier.Confirm (the SubscribeURL host check included), the
	// same code the webhook runs. Everything else is handled as before:
	// an UnsubscribeConfirmation is logged and deleted, never acted on.
	confirm := c.Config.Confirms() && env.Type == "SubscriptionConfirmation"

	res := c.Server.Handle(env, confirm)

	switch res.verdict {
	case verdictRejected:
		c.reject(ctx, m, hb, res.topic, res.reason, res.detail)
	case verdictFailed:
		c.Metrics.SQSFailed.Inc()
		c.Logger.Warn("alertmanager did not accept the alert; leaving the message for redelivery",
			"messageId", id, "topic", res.topic)
	default:
		if confirm && res.verdict == verdictOK {
			c.Metrics.SQSConfirmed.Inc()
			c.Logger.Info("confirmed a subscription found in the queue", "messageId", id, "topic", res.topic)
		}

		c.Metrics.SQSProcessed.Inc()
		c.delete(ctx, m, hb)
	}
}

// reject counts and logs a rejection, then decides the message's fate.
// A message that can never succeed and carries nothing worth keeping
// (malformed, an unsupported type) is deleted. A message
// rejected for its topic or its signature, or whose confirmation failed, is KEPT: a topic missing from the
// allow-list is usually our own configuration mistake, and the alert it
// carries must not be lost (it can be redriven from the dead-letter queue
// once the list is fixed); a bad signature is evidence; a failed confirmation (network or AWS error) must be retried. Left on the queue,
// it returns after the visibility timeout until the queue's redrive policy
// moves it to the dead-letter queue.
func (c *SQSConsumer) reject(ctx context.Context, m types.Message, hb *visibilityHeartbeat, topic, reason, detail string) {
	c.Server.countRejected(topic, reason, detail)
	c.Metrics.SQSRejected.WithLabelValues(reason).Inc()

	if reason == ReasonTopic || reason == ReasonSignature || reason == ReasonConfirmation {
		c.Logger.Warn("queue message rejected and kept for the dead-letter queue", "messageId", aws.ToString(m.MessageId), "reason", reason)
		return
	}

	c.Logger.Warn("queue message rejected and deleted", "messageId", aws.ToString(m.MessageId), "reason", reason)
	c.delete(ctx, m, hb)
}

func (c *SQSConsumer) delete(ctx context.Context, m types.Message, hb *visibilityHeartbeat) {
	// Stop extending before deleting: once the delete is sent the receipt
	// handle may be refused, and an extension must not follow it.
	hb.finish(m)

	_, err := c.Client.DeleteMessage(ctx, &sqs.DeleteMessageInput{
		QueueUrl:      aws.String(c.Config.QueueURL),
		ReceiptHandle: m.ReceiptHandle,
	})
	if err != nil {
		c.Metrics.SQSDeleteErrors.Inc()
		c.Logger.Error("deleting a handled queue message; it will be delivered again",
			"messageId", aws.ToString(m.MessageId), "error", err)

		return
	}

	c.Metrics.SQSDeleted.Inc()
}

// visibilityHeartbeat keeps the messages of one received batch invisible to
// other consumers for as long as this consumer still holds them. A message
// is outstanding from the receive until it is deleted or finished with, and
// that includes the messages waiting in the batch behind a slow one. Every
// interval (half the visibility timeout) each outstanding message is set
// to the full timeout again with ChangeMessageVisibility.
//
// An extension that fails (for example the role lacks
// sqs:ChangeMessageVisibility, as when the image is deployed before the
// policy) never affects processing: it is logged, counted, and that message
// is not extended again. The batch then behaves as it did without a
// heartbeat. A nil *visibilityHeartbeat does nothing.
type visibilityHeartbeat struct {
	c    *SQSConsumer
	mu   sync.Mutex
	open map[string]types.Message // by receipt handle
	quit chan struct{}
	done chan struct{}
}

// extendCallTimeout bounds one ChangeMessageVisibility call, so a hung call
// cannot hold up the message being processed (finish waits for it).
const extendCallTimeout = 10 * time.Second

func (c *SQSConsumer) startHeartbeat(ctx context.Context, msgs []types.Message) *visibilityHeartbeat {
	timeout := time.Duration(c.Config.VisibilityTimeoutSeconds) * time.Second

	interval := c.HeartbeatInterval
	if interval <= 0 {
		interval = timeout / 2
	}

	if len(msgs) == 0 || timeout <= 0 || interval <= 0 {
		return nil
	}

	h := &visibilityHeartbeat{
		c: c, open: make(map[string]types.Message, len(msgs)),
		quit: make(chan struct{}), done: make(chan struct{}),
	}

	for _, m := range msgs {
		if m.ReceiptHandle != nil {
			h.open[*m.ReceiptHandle] = m
		}
	}

	go func() {
		defer close(h.done)

		t := time.NewTicker(interval)
		defer t.Stop()

		for {
			select {
			case <-h.quit:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				h.extend(ctx)
			}
		}
	}()

	return h
}

// finish stops extending m. When it returns no further extension of m is
// started.
func (h *visibilityHeartbeat) finish(m types.Message) {
	if h == nil || m.ReceiptHandle == nil {
		return
	}

	h.mu.Lock()
	delete(h.open, *m.ReceiptHandle)
	h.mu.Unlock()
}

// stop ends the heartbeat and waits for it.
func (h *visibilityHeartbeat) stop() {
	if h == nil {
		return
	}

	close(h.quit)
	<-h.done
}

func (h *visibilityHeartbeat) extend(ctx context.Context) {
	c := h.c

	h.mu.Lock()
	defer h.mu.Unlock()

	for handle, m := range h.open {
		callCtx, cancel := context.WithTimeout(ctx, extendCallTimeout)
		_, err := c.Client.ChangeMessageVisibility(callCtx, &sqs.ChangeMessageVisibilityInput{
			QueueUrl:          aws.String(c.Config.QueueURL),
			ReceiptHandle:     m.ReceiptHandle,
			VisibilityTimeout: int32(c.Config.VisibilityTimeoutSeconds),
		})

		cancel()

		if err != nil {
			delete(h.open, handle)

			if ctx.Err() != nil {
				return
			}

			c.Metrics.SQSExtendErrors.Inc()
			c.Logger.Warn("extending the visibility of a queue message failed; it is not extended again "+
				"and may be delivered to another consumer if it outlives the timeout",
				"messageId", aws.ToString(m.MessageId), "error", err)

			continue
		}

		c.Metrics.SQSExtended.Inc()
	}
}
