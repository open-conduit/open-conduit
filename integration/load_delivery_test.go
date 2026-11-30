package integration_test

import (
	"strings"
	"testing"
)

// deliveryKey reads the key delivery returned out of an Event's delivery ID:
// its last path segment, without the content hash Slack appends after "@"
// ("delivery/rate10-gh-2" and "channel/C/thread/T/message/T@hash"). It must
// match exactly: a substring match would also take "delivery/rate10-gh-20"
// for "rate10-gh-2" and give that Event the earlier delivery's ack time.
func deliveryKey(id string) string {
	key := id[strings.LastIndexByte(id, '/')+1:]
	key, _, _ = strings.Cut(key, "@")
	return key
}

// TestDeliveryKeyMatchesExactly checks the ingress scenario's match of an
// Event to its delivery. The substring match it replaced gave GitHub delivery
// 20 the ack time of delivery 2, which put a 26 s p95 on the 10/s row.
func TestDeliveryKeyMatchesExactly(t *testing.T) {
	for id, want := range map[string]string{
		"delivery/rate10-gh-2":  "rate10-gh-2",
		"delivery/rate10-gh-20": "rate10-gh-20",
		"channel/C0SUPPORT/thread/1796014993.889476/message/1796014993.889476@2044aeb1": "1796014993.889476",
	} {
		if got := deliveryKey(id); got != want {
			t.Errorf("deliveryKey(%q) = %q, want %q", id, got, want)
		}
	}
}
