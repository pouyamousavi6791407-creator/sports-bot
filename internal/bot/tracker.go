package bot

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"xbet-api/internal/model"
)

const (
	trackInterval = 10 * time.Second // edit cadence; Telegram allows about 1 edit/sec per chat
	trackDuration = 20 * time.Minute // a tracker always stops after this long
	maxTrackers   = 100              // global cap on live trackers
	maxFailures   = 5                // consecutive fetch/edit failures before giving up
)

// trackKey identifies one bot message (chat + message id).
type trackKey struct {
	chat, msg int64
}

// tracker is one running live-update loop bound to a message.
type tracker struct {
	cancel context.CancelFunc
}

// trackers is the registry of running live-update loops.
type trackers struct {
	mu sync.Mutex
	m  map[trackKey]*tracker
}

// startTracking starts a live-update loop for an event on a message.
// It returns false when the global tracker cap is reached.
func (b *Bot) startTracking(k trackKey, eid int64) bool {
	b.tr.mu.Lock()
	defer b.tr.mu.Unlock()
	if old, ok := b.tr.m[k]; ok {
		old.cancel()
	} else if len(b.tr.m) >= maxTrackers {
		return false
	}
	ctx, cancel := context.WithTimeout(b.root, trackDuration)
	t := &tracker{cancel: cancel}
	b.tr.m[k] = t
	go b.trackLoop(ctx, k, t, eid)
	return true
}

// stopTracking stops the loop bound to a message, if any.
func (b *Bot) stopTracking(k trackKey) {
	b.tr.mu.Lock()
	defer b.tr.mu.Unlock()
	if t, ok := b.tr.m[k]; ok {
		t.cancel()
		delete(b.tr.m, k)
	}
}

// trackLoop refreshes the message every trackInterval until the game ends,
// the user stops it, the deadline passes, or fetching keeps failing.
func (b *Bot) trackLoop(ctx context.Context, k trackKey, t *tracker, eid int64) {
	defer func() {
		b.tr.mu.Lock()
		if b.tr.m[k] == t {
			delete(b.tr.m, k)
		}
		b.tr.mu.Unlock()
		t.cancel()
	}()

	ticker := time.NewTicker(trackInterval)
	defer ticker.Stop()

	var last *model.EventDetail
	failures := 0
	ended := false

	for ctx.Err() == nil {
		d, err := b.fetchFresh(ctx, eid)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			failures++
			log.Printf("bot: tracking event %d: %v", eid, err)
			if failures >= maxFailures {
				break
			}
		} else {
			failures = 0
			finished := d.Status == model.StatusFinished
			mode := modeTracking
			if finished {
				mode = modeNormal
			}
			editErr := b.editTracked(k, b.eventView(d, last, mode, time.Now()))
			if wait := retryAfter(editErr); wait > 0 {
				if !sleep(ctx, wait) {
					break
				}
			} else if editErr != nil && !isNotModified(editErr) {
				log.Printf("bot: tracking edit: %v", editErr)
				failures++
			}
			last = &d
			if finished {
				ended = true
				break
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}

	// Timed out or failing (not stopped by the user): leave a clean final view.
	if !ended && last != nil && !errors.Is(ctx.Err(), context.Canceled) {
		_ = b.editTracked(k, b.eventView(*last, nil, modeEnded, time.Now()))
	}
}

// editTracked edits the tracked message; "not modified" is treated as success.
func (b *Bot) editTracked(k trackKey, s screen) error {
	ctx, cancel := context.WithTimeout(b.root, 10*time.Second)
	defer cancel()
	err := b.tg.EditMessageText(ctx, k.chat, k.msg, clip(s.text), s.kb)
	if isNotModified(err) {
		return nil
	}
	return err
}
