package chatcompletions

// SetBatchBytes lowers batchBytes until restore is called, so a test needs
// no megabytes of conversation to reach it.
func SetBatchBytes(n int64) (restore func()) {
	was := batchBytes
	batchBytes = n
	return func() { batchBytes = was }
}
