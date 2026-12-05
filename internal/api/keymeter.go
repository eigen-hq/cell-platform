package api

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/eigen-hq/eigen-platform/internal/cell"
	"github.com/eigen-hq/eigen-platform/internal/store"
)

// MeterKeys counts, every tick, the tokens of keys from outside, which
// report nothing themselves, and stops the keys at their budget (E-232).
// The gateway's sums count since it started: the meter keeps the last ones
// and records what grew. The first read after the API starts only sets
// them, so tokens used while the API was down are not counted.
//
// ponytail: a key may overshoot its budget by what it spends in one tick;
// a tokens-per-hour limit bounds that.
func (s *Server) MeterKeys(ctx context.Context, every time.Duration) {
	var last map[series]sums
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if next, err := s.meterKeys(ctx, last); err != nil {
			s.log().Error("key meter", "err", err)
		} else {
			last = next
		}
		// Also without new tokens: a new month lets stopped keys go on.
		if err := s.stopKeysNow(ctx); err != nil {
			s.log().Error("key stop", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// meterKeys records what the keys' sums grew since last and gives the sums
// to keep; on an error last stays, and the next tick counts what this one
// missed.
func (s *Server) meterKeys(ctx context.Context, last map[series]sums) (map[series]sums, error) {
	ts, err := s.gatewayTokens(ctx)
	if err != nil {
		return nil, err
	}
	if last == nil || s.Usage == nil {
		return ts, nil
	}
	us := keysGrown(last, ts)
	if len(us) == 0 {
		return ts, nil
	}
	if err := s.Usage.RecordGatewayUsage(ctx, us); err != nil {
		return nil, err
	}
	s.warnLater(ctx)
	return ts, nil
}

// keysGrown is what the sums of keys from outside grew from last to now. A sum
// below its last one counts in full: the gateway started again.
func keysGrown(last, now map[series]sums) []store.GatewayUsage {
	var out []store.GatewayUsage
	for k, t := range now {
		if !strings.HasPrefix(k.account, cell.ClientPrefix) && !strings.HasPrefix(k.account, cell.AppAccountPrefix) {
			continue
		}
		if l, ok := last[k]; ok && t.input >= l.input && t.output >= l.output {
			t = sums{t.input - l.input, t.output - l.output}
		}
		if t.input > 0 || t.output > 0 {
			out = append(out, store.GatewayUsage{Account: k.account, Model: k.model, Input: t.input, Output: t.output})
		}
	}
	slices.SortFunc(out, func(a, b store.GatewayUsage) int {
		return strings.Compare(a.Account+" "+a.Model, b.Account+" "+b.Model)
	})
	return out
}

func (s *Server) stopKeysNow(ctx context.Context) error {
	b, err := s.budget(ctx)
	if err != nil {
		return err
	}
	return s.stopKeys(ctx, b)
}

// stopKeys marks the keys at their budget on ConfigMap ModelKeys; the
// operator leaves them out of the gateway, which then refuses them.
func (s *Server) stopKeys(ctx context.Context, b Budget) error {
	sp, err := s.spent(ctx, b)
	if err != nil {
		return err
	}
	cm, err := s.modelKeysMap(ctx)
	if err != nil || cm.Name == "" {
		return err
	}
	var stop []string
	for _, name := range sp.KeysReached {
		if _, ok := cm.Data[name]; ok {
			stop = append(stop, name)
		}
	}
	want := map[string]string{cell.ModelKeysStopped: strings.Join(stop, " "), cell.ModelAppsStopped: strings.Join(sp.AppsReached, " ")}
	patch := map[string]any{}
	for k, v := range want {
		switch {
		case cm.Annotations[k] == v:
		case v == "":
			patch[k] = nil
		default:
			patch[k] = v
		}
	}
	if len(patch) == 0 {
		return nil
	}
	return s.patchModelKeys(ctx, map[string]any{"metadata": map[string]any{"annotations": patch}})
}
