package license

import (
	"slices"
	"time"
)

// State is where a license stands on its timeline.
type State string

const (
	// Licensed means the license has not expired.
	Licensed State = "licensed"
	// Grace means the license has expired but is inside its grace period.
	Grace State = "grace"
	// Floor means there is no valid license, or it expired past grace.
	Floor State = "floor"

	// DefaultGrace is the longest grace period after expiry.
	DefaultGrace = 14 * 24 * time.Hour
)

// Timeline is a license's state at one instant and the whole seconds until
// its next deadline.
type Timeline struct {
	State                 State `json:"state"`
	SecondsToDeadline     int64 `json:"seconds_to_deadline"`
	GraceSecondsRemaining int64 `json:"grace_seconds_remaining"`
}

// ClampGrace limits grace to the range [0, DefaultGrace].
func ClampGrace(grace time.Duration) time.Duration {
	return min(max(0, grace), DefaultGrace)
}

// Evaluate places now on the timeline of a license expiring at exp. Expiry
// is inclusive. A tier other than "trial" then gets grace, clamped with
// [ClampGrace], before reaching [Floor].
func Evaluate(now, exp time.Time, tier string, grace time.Duration) Timeline {
	if exp.IsZero() {
		return Timeline{State: Floor}
	}
	if !now.After(exp) {
		return Timeline{State: Licensed, SecondsToDeadline: int64(exp.Sub(now) / time.Second)}
	}
	deadline := exp.Add(ClampGrace(grace))
	if tier != "trial" && !now.After(deadline) {
		remaining := int64(deadline.Sub(now) / time.Second)
		return Timeline{State: Grace, SecondsToDeadline: remaining, GraceSecondsRemaining: remaining}
	}
	return Timeline{State: Floor}
}

// Status is the redacted local view of the configured license, as written to
// and read from the host projection.
type Status struct {
	Timeline
	Valid     bool              `json:"valid"`
	Reason    string            `json:"reason,omitempty"`
	Subject   string            `json:"sub,omitempty"`
	Tier      string            `json:"tier,omitempty"`
	JTI       string            `json:"jti,omitempty"`
	Features  []string          `json:"features,omitempty"`
	Limits    map[string]uint64 `json:"limits,omitempty"`
	Expires   *time.Time        `json:"exp,omitempty"`
	CheckedAt time.Time         `json:"checked_at"`
	Until     time.Time         `json:"until"`
}

// Entitled reports whether the license is valid and licensed or in grace.
func (s Status) Entitled() bool {
	return s.Valid && (s.State == Licensed || s.State == Grace)
}

// HasFeature reports whether an entitled license grants the named feature.
func (s Status) HasFeature(name string) bool {
	return s.Entitled() && slices.Contains(s.Features, name)
}

// Limit returns the named limit; ok is false unless the license is entitled.
func (s Status) Limit(name string) (uint64, bool) {
	value, ok := s.Limits[name]
	return value, ok && s.Entitled()
}

// Warning returns a renewal notice for the operator, or "" when none is due.
func (s Status) Warning() string {
	switch {
	case s.State == Grace:
		return "Kit Pro license is in grace. Renew before grace ends."
	case s.State == Licensed && s.SecondsToDeadline <= int64(DefaultGrace/time.Second):
		return "Kit Pro license expires within 14 days. Renew before it expires."
	case s.Valid && s.State == Floor:
		return "Kit Pro license has expired."
	default:
		return ""
	}
}
