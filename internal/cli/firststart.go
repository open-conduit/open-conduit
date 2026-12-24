package cli

import (
	"fmt"
	"time"
)

// FirstStart is what the first start of a release that changes the stored
// format does before the daemon answers: it bundles the state as it stands and
// verifies the bundle, which is the way back to this release.
type FirstStart struct {
	RecordFormat   uint32 `json:"record_format"`
	ToRecordFormat uint32 `json:"to_record_format"`
	// Bytes is about what the bundle copies, zero when the database isn't on
	// this machine to be sized.
	Bytes int64 `json:"bytes,omitempty"`
}

// A bundle is taken and verified at about bundleRate bytes a second on an idle
// laptop (`make bench-upgrade`), and has taken three times as long on a busy
// one.
const (
	bundleRate = 60_000_000
	bundleBusy = 3
)

// Notice says it to the person about to upgrade.
func (f FirstStart) Notice() string {
	size, long := "", "How long that takes depends on the size of the database."
	if f.Bytes > 0 {
		size = " (about " + FormatSize(f.Bytes) + ")"
		idle := time.Duration(f.Bytes/bundleRate) * time.Second
		low, high := minutes(idle), minutes(bundleBusy*idle)
		switch {
		case high <= 1:
			long = "That takes about a minute or less."
		case low == high:
			long = fmt.Sprintf("That takes roughly %d minutes.", high)
		default:
			long = fmt.Sprintf("That takes roughly %d to %d minutes.", low, high)
		}
	}
	return "This release changes the stored record format. Its first start takes and verifies a backup of the state" + size + " before the daemon answers, and no agent runs meanwhile. " + long + " Don't restart it while it does."
}

// minutes is d in minutes, rounded up.
func minutes(d time.Duration) int64 { return int64((d + time.Minute - 1) / time.Minute) }
