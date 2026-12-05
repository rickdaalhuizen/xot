package main

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestRotatingFileKeepsDiskUseBoundedAndTheNewestBytes(t *testing.T) {
	const maxBytes = 1000
	for seed := int64(1); seed <= 50; seed++ {
		rng := rand.New(rand.NewSource(seed))
		path := filepath.Join(t.TempDir(), "xot.log")
		w, err := openRotating(path, maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		var all []byte
		for i := 0; i < 200; i++ {
			chunk := bytes.Repeat([]byte{byte('a' + i%26)}, 1+rng.Intn(maxBytes))
			if _, err := w.Write(chunk); err != nil {
				t.Fatal(err)
			}
			all = append(all, chunk...)

			active, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(active) > maxBytes {
				t.Fatalf("seed %d write %d: active file is %d bytes, over %d", seed, i, len(active), maxBytes)
			}
			if !bytes.HasSuffix(all, active) {
				t.Fatalf("seed %d write %d: active file is not the tail of what was written", seed, i)
			}
			if old, err := os.ReadFile(path + ".1"); err == nil {
				if len(old) > maxBytes {
					t.Fatalf("seed %d write %d: rotated file is %d bytes, over %d", seed, i, len(old), maxBytes)
				}
				if !bytes.HasSuffix(all, append(old, active...)) {
					t.Fatalf("seed %d write %d: rotated plus active file is not the tail of what was written", seed, i)
				}
			}
		}
	}
}

func TestRotatingFileAppendsToAnExistingLogAfterARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "xot.log")
	first, err := openRotating(path, 1000)
	if err != nil {
		t.Fatal(err)
	}
	first.Write([]byte("before\n"))
	second, err := openRotating(path, 1000)
	if err != nil {
		t.Fatal(err)
	}
	second.Write([]byte("after\n"))
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "before\nafter\n" {
		t.Fatalf("log = %q", got)
	}
}
