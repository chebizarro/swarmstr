//go:build !windows

package main

import "context"

func platformService(context.Context, []string) bool { return false }
