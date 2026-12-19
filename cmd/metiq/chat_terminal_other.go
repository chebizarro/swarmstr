//go:build !darwin && !linux && !windows

package main

import "errors"

func chatNoEcho(int) (func() error, error) {
	return nil, errors.New("hidden terminal input is unsupported on this platform")
}
