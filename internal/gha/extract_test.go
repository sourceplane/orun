package gha

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func tarball(t *testing.T, entries ...tar.Header) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		body := []byte(nil)
		if h.Typeflag == tar.TypeReg {
			body = []byte("content")
			h.Size, h.Mode = int64(len(body)), 0o644
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func TestExtractMakesLinksWhateverTheirOrder(t *testing.T) {
	dst := t.TempDir()
	err := extractTarGzStream(tarball(t,
		tar.Header{Name: "repo/second", Linkname: "first", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "repo/first", Linkname: "lib/file", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "repo/bin/up", Linkname: "../lib", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "repo/lib/file", Typeflag: tar.TypeReg},
	), dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"first", "second", "bin/up/file"} {
		if b, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(p))); err != nil || string(b) != "content" {
			t.Errorf("%s: %q, %v", p, b, err)
		}
	}
}

func TestExtractStaysInsideTheAction(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "action")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := extractTarGzStream(tarball(t, tar.Header{Name: "repo/../../outside/f", Typeflag: tar.TypeReg}), dst); err == nil {
		t.Error("an entry outside the action must be refused")
	}

	// Links that lead out, directly or through one another, or nowhere.
	err := extractTarGzStream(tarball(t,
		tar.Header{Name: "repo/abs", Linkname: outside, Typeflag: tar.TypeSymlink},
		tar.Header{Name: "repo/up", Linkname: "../outside", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "repo/sub/top", Linkname: "..", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "repo/chain", Linkname: "sub/top/../outside/secret", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "repo/dangling", Linkname: "missing", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "repo/sub/outside/secret", Typeflag: tar.TypeReg}, // what "chain" names on paper
		tar.Header{Name: "repo/ok", Typeflag: tar.TypeReg},
	), dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"abs", "up", "chain", "dangling"} {
		if _, err := os.Lstat(filepath.Join(dst, p)); err == nil {
			t.Errorf("%s must not be made", p)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "ok")); err != nil {
		t.Error("the rest of the archive is still extracted")
	}
	if b, _ := os.ReadFile(secret); string(b) != "theirs" {
		t.Errorf("written outside the action: %q", b)
	}
	if left, _ := os.ReadDir(outside); len(left) != 1 {
		t.Errorf("written outside the action: %v", left)
	}
}
