package archive

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func makeTestTar(t *testing.T, entries []struct {
	name     string
	typeflag byte
	body     string
	linkname string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0644,
			Size:     int64(len(e.body)),
			Typeflag: e.typeflag,
			Linkname: e.linkname,
		}
		if e.typeflag == tar.TypeDir {
			hdr.Mode = 0755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %q: %v", e.name, err)
		}
		if e.typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("write body %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	return buf.Bytes()
}

func TestUntarValid(t *testing.T) {
	dst := t.TempDir()
	raw := makeTestTar(t, []struct {
		name     string
		typeflag byte
		body     string
		linkname string
	}{
		{name: "sub", typeflag: tar.TypeDir},
		{name: "sub/dump.sql", typeflag: tar.TypeReg, body: "SELECT 1;"},
	})
	if err := Untar(bytes.NewReader(raw), dst); err != nil {
		t.Fatalf("expected valid tar to extract, got: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "sub", "dump.sql"))
	if err != nil {
		t.Fatalf("read extracted file: %v", err)
	}
	if string(got) != "SELECT 1;" {
		t.Fatalf("unexpected content: %q", got)
	}
}

func TestUntarRejectsTraversalAndLinks(t *testing.T) {
	cases := []struct {
		name     string
		typeflag byte
		linkname string
	}{
		{name: "../escape.sh", typeflag: tar.TypeReg},
		{name: "sub/../../escape.sh", typeflag: tar.TypeReg},
		{name: "/tmp/abs.sh", typeflag: tar.TypeReg},
		{name: "sym", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
		{name: "hard", typeflag: tar.TypeLink, linkname: "/etc/passwd"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dst := filepath.Join(parent, "extract")
			if err := os.MkdirAll(dst, 0755); err != nil {
				t.Fatal(err)
			}
			raw := makeTestTar(t, []struct {
				name     string
				typeflag byte
				body     string
				linkname string
			}{
				{name: tc.name, typeflag: tc.typeflag, body: "x", linkname: tc.linkname},
			})
			if err := Untar(bytes.NewReader(raw), dst); err == nil {
				t.Fatalf("expected error for malicious entry %q, got nil", tc.name)
			}
		})
	}
}
