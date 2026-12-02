package store

// SetReapLimitsForTest overrides the per-batch row limit and maximum batch
// iterations on s for deterministic multi-batch reaper integration testing.
func SetReapLimitsForTest(s *Store, batchLimit int32, maxBatches int) {
	if s == nil {
		return
	}
	s.reapBatchLimit = batchLimit
	s.maxReapBatches = maxBatches
}
