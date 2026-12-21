//go:build !windows && !cgo

package qcow

type Qcow = PureQcow

func Open(path string) (*Qcow, error) {
	return OpenPure(path)
}
