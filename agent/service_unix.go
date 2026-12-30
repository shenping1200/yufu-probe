//go:build !windows

package main

func runAsService(fn func()) { fn() }
