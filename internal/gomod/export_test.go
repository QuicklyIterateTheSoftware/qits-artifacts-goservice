package gomod

// SetAfterCacheMiss installs the afterCacheMiss hook and returns a function
// that removes it.
func SetAfterCacheMiss(f func(kind, key string)) (restore func()) {
	afterCacheMiss.Store(&f)
	return func() { afterCacheMiss.Store(nil) }
}
