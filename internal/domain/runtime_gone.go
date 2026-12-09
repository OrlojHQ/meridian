package domain

import (
	"fmt"
	"time"
)

// RuntimeGone is the Capsule failure code for a runtime whose provider
// resource expired or was removed outside Meridian (ADR 0079). The runtime
// and its workspace are gone; the only recovery is a fresh runtime for the
// same Capsule. It is persisted in capsules.failure_code, so clients and the
// retry path never classify a failure by its text.
const RuntimeGone PullFailureCode = "runtime_gone"

// RuntimeGoneMessage returns the user-readable failure sentence for a
// Capsule whose provider resource no longer exists. idleTTL is the
// provider's idle lifetime, or zero for a provider without one.
func RuntimeGoneMessage(idleTTL time.Duration) string {
	if idleTTL > 0 {
		return fmt.Sprintf("Capsule runtime expired after %s; workspace was removed.", formatIdleTTL(idleTTL))
	}
	return "Capsule runtime was removed; workspace is no longer available."
}

// RuntimeGoneRunFailure returns the failure sentence for an in-flight Run
// whose Capsule runtime disappeared.
func RuntimeGoneRunFailure(idleTTL time.Duration) string {
	if idleTTL > 0 {
		return fmt.Sprintf("Capsule runtime expired after %s; workspace was removed.", formatIdleTTL(idleTTL))
	}
	return "Capsule runtime was removed while this Run was active; workspace is no longer available."
}

// IsRuntimeGone reports whether the Capsule failed because its provider
// runtime expired or was removed.
func (c Capsule) IsRuntimeGone() bool {
	return c.State == CapsuleFailed && c.FailureCode == RuntimeGone
}

func formatIdleTTL(ttl time.Duration) string {
	if ttl >= time.Hour && ttl%time.Hour == 0 {
		hours := int(ttl / time.Hour)
		if hours == 1 {
			return "1 idle hour"
		}
		return fmt.Sprintf("%d idle hours", hours)
	}
	if ttl >= time.Minute && ttl%time.Minute == 0 {
		minutes := int(ttl / time.Minute)
		if minutes == 1 {
			return "1 idle minute"
		}
		return fmt.Sprintf("%d idle minutes", minutes)
	}
	return ttl.String() + " idle"
}
