package ffmpeg

import (
	"bytes"
	"compress/gzip"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func pack(s string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

func TestUnpack(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bin")
	one, err := unpack(pack("#!/bin/sh\necho one\n"), dir)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(one).Output(); err != nil || string(out) != "one\n" {
		t.Fatalf("%q %v", out, err)
	}
	if again, err := unpack(pack("#!/bin/sh\necho one\n"), dir); err != nil || again != one {
		t.Fatal("second start should reuse it", err)
	}
	two, err := unpack(pack("#!/bin/sh\necho two\n"), dir)
	if err != nil || two == one {
		t.Fatal(err)
	}
	if _, err := os.Stat(one); err == nil {
		t.Error("the old version was left behind")
	}
	cut := pack("#!/bin/sh\necho three\n")
	if _, err := unpack(cut[:len(cut)-6], dir); err == nil {
		t.Error("a damaged copy was accepted")
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("leftovers: %v", left)
	}
}
