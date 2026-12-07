package domain

import (
	"fmt"
	"strings"
	"time"
)

const (
	// RuntimeGoneFailureCode is the public API failureCode emitted when a
	// Capsule failed because its underlying provider runtime expired or was
	// removed. It is derived from the canonical failure text so no database
	// schema migration is required.
	RuntimeGoneFailureCode = "runtime_gone"

	runtimeExpiredPrefix = "Capsule runtime expired after "
	runtimeRemovedPrefix = "Capsule runtime was removed externally"
)

// RuntimeGoneMessage returns a clear, user-readable failure sentence when a
// non-deleted Capsule's underlying provider resource no longer exists.
func RuntimeGoneMessage(idleTTL time.Duration) string {
	if idleTTL > 0 {
		return fmt.Sprintf("%s%s; workspace was removed.", runtimeExpiredPrefix, formatIdleTTL(idleTTL))
	}
	return runtimeRemovedPrefix + "; workspace is no longer available."
}

// RuntimeGoneRunFailure returns a clear failure sentence for an in-flight Run
// whose Capsule runtime disappeared.
func RuntimeGoneRunFailure(idleTTL time.Duration) string {
	if idleTTL > 0 {
		return fmt.Sprintf("Capsule runtime expired after %s; workspace was removed.", formatIdleTTL(idleTTL))
	}
	return "Capsule runtime was removed while this Run was active; workspace is no longer available."
}

// IsRuntimeGoneFailure reports whether failure is one of Meridian's canonical
// runtime-gone sentences.
func IsRuntimeGoneFailure(failure string) bool {
	return strings.HasPrefix(failure, runtimeExpiredPrefix) ||
		strings.HasPrefix(failure, runtimeRemovedPrefix)
}

// IsRuntimeGone reports whether the Capsule failed because its provider
// runtime expired or was deleted.
func (c Capsule) IsRuntimeGone() bool {
	return c.State == CapsuleFailed && IsRuntimeGoneFailure(c.Failure)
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
