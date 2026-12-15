package service

import (
	"bytes"
	"context"
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"net"
	"net/http"
	"time"
)

type bindAttempt func(model.PersonalInferenceCharge, int, string) (int64, error)

func earliestExpiry(deadline, observed int64) int64 {
	if observed == -1 {
		return deadline
	}
	return min(deadline, observed)
}

// The private socket binds a negative receipt to the exact envelope.
// Bare 409s, lost responses and malformed replies never permit another POST.
func negativeReceipt(resp *http.Response, body []byte) string {
	if resp.StatusCode != http.StatusConflict || len(resp.Header.Values("X-Wallet-Outcome")) != 1 || len(resp.Header.Values("X-Wallet-Proof")) != 1 || resp.Header.Get("X-Wallet-Proof") != digestOAuth(string(body)) {
		return ""
	}
	switch resp.Header.Get("X-Wallet-Outcome") {
	case "rejected", "empty", "denied":
		return resp.Header.Get("X-Wallet-Outcome")
	}
	return ""
}

func sendShared(transport http.RoundTripper, c *gin.Context, ctx context.Context, b *personalCharge, username string, q managedQuote, messages []managedMessage, key string, expires int64, bind bindAttempt, settle settleUsage) {
	fail := func(status int) {
		if !c.Writer.Written() {
			c.AbortWithStatusJSON(status, gin.H{"error": "managed_chat_unavailable"})
		}
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		fail(503)
		return
	}
	expires = min(expires, deadline.Unix())
	tried := []int{}
	next := b.receipt.ChannelID
	for {
		r := b.receipt
		if ctx.Err() != nil || time.Now().Unix() >= expires {
			fail(403)
			return
		}
		locked, err := bind(r, next, key)
		if err != nil {
			fail(403)
			return
		}
		expires = earliestExpiry(expires, locked)
		if next != r.ChannelID {
			r.ChannelID = next
			r.Version++
			b.receipt = r
			if ctx.Err() != nil || time.Now().Unix() >= expires {
				fail(403)
				return
			}
			locked, err = bind(r, next, key)
			expires = earliestExpiry(expires, locked)
			if err != nil {
				fail(403)
				return
			}
		}
		tried = append(tried, next)
		until := min(time.Now().Unix()+5, expires)
		envelope := gin.H{"version": q.Version, "model": q.Model, "input_limit": q.InputLimit, "output_limit": q.OutputLimit, "quote": digestOAuth(r.Metering), "receipt": r.Ref, "payer": r.UserID, "amount": r.Amount, "channel": r.ChannelID, "attempt": r.Version, "until": until, "messages": messages, "reasoning_effort": q.Effort}
		if q.ProviderNano != 0 {
			envelope["provider_nano"] = q.ProviderNano
		}
		body, err := common.Marshal(envelope)
		if err != nil || len(body) > 32768 {
			fail(400)
			return
		}
		upstream, stop := context.WithDeadline(context.WithoutCancel(ctx), deadline)
		req, err := http.NewRequestWithContext(upstream, http.MethodPost, "http://wallet/chat", bytes.NewReader(body))
		if err != nil || ctx.Err() != nil || time.Now().Unix() >= until {
			stop()
			fail(403)
			return
		}
		req.GetBody = nil
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Wallet-Version", "shared-1")
		b.settlementStarted = true
		resp, err := transport.RoundTrip(req)
		if err != nil {
			var dial *net.OpError
			if errors.As(err, &dial) && dial.Op == "dial" && dial.Net == "unix" {
				b.settlementStarted = false
			}
			stop()
			fail(502)
			return
		}
		if resp.StatusCode == 200 {
			good := emitCharged(c, b, username, q, resp.Body, settle)
			resp.Body.Close()
			stop()
			if !good {
				fail(502)
			}
			return
		}
		outcome := negativeReceipt(resp, body)
		resp.Body.Close()
		stop()
		if outcome == "" {
			fail(502)
			return
		}
		b.settlementStarted = false
		if outcome != "rejected" || len(tried) >= 3 || ctx.Err() != nil {
			fail(502)
			return
		}
		next, key, err = model.PickWalletChannel(model.DB.WithContext(ctx), r.UserGroup, r.ModelName, tried)
		if err != nil {
			fail(502)
			return
		}
	}
}
