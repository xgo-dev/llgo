//go:build llgo && baremetal

package x509

import "errors"

var certFiles = []string{}
var certDirectories = []string{}

func (c *Certificate) systemVerify(opts *VerifyOptions) (chains [][]*Certificate, err error) {
	return nil, errors.New("x509: system certificate verification is not supported on bare metal")
}
