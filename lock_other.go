//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package main

import "os"

func flockFile(*os.File) error { return nil }
