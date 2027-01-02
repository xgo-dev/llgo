package target

// SetExecutablePathForTest overrides executablePath for unit tests and returns
// a restore function.
func SetExecutablePathForTest(fn func() (string, error)) func() {
	prev := executablePath
	executablePath = fn
	return func() { executablePath = prev }
}

// SetEmbeddedTargetsFallbackForTest overrides embeddedTargetsFallback for unit
// tests and returns a restore function.
func SetEmbeddedTargetsFallbackForTest(fn func(string) (string, error)) func() {
	prev := embeddedTargetsFallback
	embeddedTargetsFallback = fn
	return func() { embeddedTargetsFallback = prev }
}

// FindTargetsDirForTest exposes findTargetsDir to external package tests.
func FindTargetsDirForTest() (string, error) {
	return findTargetsDir()
}
