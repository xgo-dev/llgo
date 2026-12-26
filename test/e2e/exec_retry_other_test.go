//go:build !unix

package e2e

func isETXTBSY(error) bool {
	return false
}
