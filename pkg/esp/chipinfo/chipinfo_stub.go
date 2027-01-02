//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host build (go build / go vet / gopls): there is no eFuse register window
// and no SPI flash host controller, so both backends report ErrUnsupported
// instead of faking a chip. The hooks are package-level variables so host
// tests can substitute fakes and exercise Read's error and success paths.
package chipinfo

var (
	readEFuse = func() (Info, error) { return Info{}, ErrUnsupported }
	flashID   = func() (uint32, error) { return 0, ErrUnsupported }
)
