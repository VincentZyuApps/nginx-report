package main

import (
	"os"
	"path/filepath"
)

func dirOf(p string) string { return filepath.Dir(p) }

func mkdirAll(dir string, perm os.FileMode) { os.MkdirAll(dir, perm) }
