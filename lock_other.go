//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package main

func flockDir(string) (unlock func()) { return func() {} }
