package service

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const (
	promptCacheCapacity = 4096
	promptCacheTTL      = 5 * time.Minute
)

type promptKey struct {
	sessionUID string
	inputID    string
}

type promptIdentity struct {
	runtimeRef string
	runtimeUID string
	nativeID   string
	route      uint64
	purpose    agent.UserInputPurpose
	digest     string
}

type promptCacheEntry struct {
	identity promptIdentity
	finished time.Time
	receipt  runtime.InputReceipt
	err      error
}

type promptCache struct {
	mu      sync.Mutex
	entries map[promptKey]promptCacheEntry
}

func (cache *promptCache) begin(session resource.Session, input runtime.Input, now time.Time) (promptKey, bool, runtime.InputReceipt, error) {
	key := promptKey{session.Metadata.UID, input.InputID}
	identity := promptIdentity{
		runtimeRef: session.Spec.RuntimeRef, runtimeUID: session.Recovery.RuntimeUID, nativeID: session.Status.NativeID,
		route: session.Recovery.Route, purpose: input.Purpose, digest: dialogueContentDigest(input.Content),
	}
	notSent := runtime.InputReceipt{InputID: input.InputID, Acceptance: runtime.Acceptance{Sent: new(false)}}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if entry, exists := cache.entries[key]; exists {
		if entry.finished.IsZero() || now.Sub(entry.finished) < promptCacheTTL {
			if entry.identity != identity {
				return key, false, notSent, &runtime.OperationError{
					Code: "conflict", Reason: "input_identity_conflict", Message: "Prompt ID belongs to a different request",
				}
			}
			if entry.finished.IsZero() {
				return key, false, runtime.InputReceipt{InputID: input.InputID}, unknownOutcome("input_unverified", "Original input is still in flight")
			}
			if !promptCanRetry(entry.receipt, entry.err) {
				return key, false, copyPromptReceipt(entry.receipt), entry.err
			}
		}
		delete(cache.entries, key)
	}
	if len(cache.entries) >= promptCacheCapacity && !cache.evict() {
		return key, false, notSent, runtime.Exhausted("prompt_deduplication_capacity")
	}
	if cache.entries == nil {
		cache.entries = make(map[promptKey]promptCacheEntry)
	}
	cache.entries[key] = promptCacheEntry{identity: identity}
	return key, true, notSent, nil
}

func promptCanRetry(receipt runtime.InputReceipt, err error) bool {
	if receipt.Acceptance.Sent == nil || *receipt.Acceptance.Sent ||
		receipt.Acceptance.NativeAccepted != nil && *receipt.Acceptance.NativeAccepted {
		return false
	}
	if problem, ok := errors.AsType[*runtime.OperationError](err); ok {
		switch problem.Reason {
		case "session_resume_required", "input_in_flight", "session_delivery_overloaded", "session_delivery_backpressure":
			return true
		}
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (cache *promptCache) evict() bool {
	var oldest time.Time
	var candidate promptKey
	for key, entry := range cache.entries {
		if !entry.finished.IsZero() && (oldest.IsZero() || entry.finished.Before(oldest) ||
			entry.finished.Equal(oldest) && cmp.Or(cmp.Compare(key.sessionUID, candidate.sessionUID), cmp.Compare(key.inputID, candidate.inputID)) < 0) {
			oldest, candidate = entry.finished, key
		}
	}
	if oldest.IsZero() {
		return false
	}
	delete(cache.entries, candidate)
	return true
}

func (cache *promptCache) finish(key promptKey, receipt runtime.InputReceipt, err error, now time.Time) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := cache.entries[key]
	entry.finished, entry.receipt, entry.err = now, copyPromptReceipt(receipt), err
	cache.entries[key] = entry
}

func copyPromptReceipt(receipt runtime.InputReceipt) runtime.InputReceipt {
	if sent := receipt.Acceptance.Sent; sent != nil {
		receipt.Acceptance.Sent = new(*sent)
	}
	if accepted := receipt.Acceptance.NativeAccepted; accepted != nil {
		receipt.Acceptance.NativeAccepted = new(*accepted)
	}
	return receipt
}
