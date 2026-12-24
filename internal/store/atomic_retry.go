package store

import "time"

const (
	windowsRenameMaxRetries = 5
	windowsRenameBackoff    = 20 * time.Millisecond
)

func renameWithRetry(
	renameFn func(oldpath, newpath string) error,
	isRetryable func(error) bool,
	maxRetries int,
	backoff time.Duration,
	sleepFn func(time.Duration),
	oldpath, newpath string,
) error {
	var err error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		err = renameFn(oldpath, newpath)
		if err == nil {
			return nil
		}
		if attempt == maxRetries || isRetryable == nil || !isRetryable(err) {
			return err
		}
		if sleepFn != nil && backoff > 0 {
			sleepFn(backoff)
		}
	}
	return err
}
