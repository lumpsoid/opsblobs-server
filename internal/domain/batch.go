package domain

// CheckBatchSize enforces the cap on how many ops a single POST /ops may append
// (spec §9.6). It is the single home of that rule (contract §3); the caller
// supplies the injected max (config.MaxOpsPerPost). Returns ErrBatchTooLarge
// when n exceeds max.
func CheckBatchSize(n, max int) error {
	if n > max {
		return ErrBatchTooLarge
	}
	return nil
}
