// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package retry decides when to retry an upstream that failed, and how long
// to wait first: exponential backoff from Base, capped at Max, and never
// shorter than the upstream's Retry-After.
package retry

import (
	"net/http"
	"slices"
	"strconv"
	"time"
)

// DefaultStatus lists the upstream statuses retried when OnStatus is empty.
var DefaultStatus = []int{
	http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
	http.StatusServiceUnavailable, http.StatusGatewayTimeout,
}

// Policy is how one model or service retries.
type Policy struct {
	// Attempts is how many more rounds over the backends to try after the
	// first one fails. Zero disables retries.
	Attempts int
	Base     time.Duration
	Max      time.Duration
	// OnStatus lists the statuses that are worth retrying. Network errors
	// (status 0) are always retried.
	OnStatus []int
}

// Retryable reports whether a failure with this upstream status is worth
// another round. Status 0 means the request never got a response.
func (p Policy) Retryable(status int) bool {
	if status == 0 {
		return true
	}
	if len(p.OnStatus) == 0 {
		return slices.Contains(DefaultStatus, status)
	}
	return slices.Contains(p.OnStatus, status)
}

// Delay returns how long to wait before retry number attempt (0 for the
// first retry). retryAfter is the upstream's Retry-After, or 0. ok is false
// when the upstream asks for a longer wait than Max allows.
func (p Policy) Delay(attempt int, retryAfter time.Duration) (d time.Duration, ok bool) {
	if retryAfter > p.Max {
		return 0, false
	}
	d = p.Max
	if attempt < 62 && p.Base > 0 && p.Base <= p.Max>>attempt {
		d = p.Base << attempt
	}
	return max(d, retryAfter), true
}

// ParseRetryAfter reads a Retry-After header in seconds or as an HTTP date.
// It returns 0 when the header is missing, invalid or in the past.
func ParseRetryAfter(h string, now time.Time) time.Duration {
	if h == "" {
		return 0
	}
	if s, err := strconv.Atoi(h); err == nil {
		if s < 0 {
			return 0
		}
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}
