package upstream

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

// ReadSubscription reads the anthropic-ratelimit-unified-* headers; an answer without them gives Seen() == false.
func ReadSubscription(h http.Header, now time.Time) meter.SubscriptionLimits {
	return meter.SubscriptionLimits{
		Schema:              meter.SubscriptionSchema,
		ObservedAt:          now,
		Status:              meter.SubscriptionStatus(h.Get(meter.HeaderUnifiedStatus)),
		ResetAt:             unixHeader(h, meter.HeaderUnifiedReset),
		RepresentativeClaim: h.Get(meter.HeaderUnifiedClaim),
		FallbackPercentage:  floatHeader(h, meter.HeaderUnifiedFallbackPct),
		OverageStatus:       meter.SubscriptionStatus(h.Get(meter.HeaderUnifiedOverageStatus)),
		OverageReason:       h.Get(meter.HeaderUnifiedOverageReason),
		FiveHour:            readWindow(h, meter.HeaderUnified5hStatus, meter.HeaderUnified5hUtilization, meter.HeaderUnified5hReset),
		SevenDay:            readWindow(h, meter.HeaderUnified7dStatus, meter.HeaderUnified7dUtilization, meter.HeaderUnified7dReset),
	}
}

func readWindow(h http.Header, status, util, reset string) meter.SubscriptionWindow {
	w := meter.SubscriptionWindow{
		Status:      meter.SubscriptionStatus(h.Get(status)),
		Utilization: floatHeader(h, util),
		ResetAt:     unixHeader(h, reset),
	}
	w.Seen = w.Status != "" || h.Get(util) != ""
	return w
}

func floatHeader(h http.Header, name string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(h.Get(name)), 64)
	if err != nil {
		return 0
	}
	return v
}

func unixHeader(h http.Header, name string) time.Time {
	v, err := strconv.ParseInt(strings.TrimSpace(h.Get(name)), 10, 64)
	if err != nil || v <= 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

// HeaderNames lists the lower-cased header names of an answer, sorted; values are never kept.
func HeaderNames(h http.Header) []string {
	names := make([]string, 0, len(h))
	for k := range h {
		names = append(names, strings.ToLower(k))
	}
	sort.Strings(names)
	return names
}
