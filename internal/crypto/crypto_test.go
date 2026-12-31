package crypto

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func ring(t testing.TB) *Keyring {
	t.Helper()
	k, err := Parse("1:" + NewKey())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSealOpen(t *testing.T) {
	k := ring(t)
	for _, n := range []int{0, 1, 2, 3, 767, 768, 769, 5 << 20} {
		plain := bytes.Repeat([]byte("ab\x00"), n/3+1)[:n]
		before := bytes.Clone(plain)
		sealed, err := k.Seal("request:1:body", plain)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(plain, before) {
			t.Fatalf("%d bytes: Seal changed its input", n)
		}
		got, err := k.Open("request:1:body", sealed)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("%d bytes: opened to %d bytes, err %v", n, len(got), err)
		}
		if _, err := k.Open("request:2:body", sealed); !errors.Is(err, ErrBadCipher) {
			t.Fatalf("%d bytes: opened for another row: %v", n, err)
		}
	}
	a, _ := k.Seal("x", []byte("same"))
	b, _ := k.Seal("x", []byte("same"))
	if a == b {
		t.Fatal("two seals of one value are the same: the nonce isn't random")
	}
}

// The stored form must not change: what one release queued, the next one (or
// the one before) has to open.
func TestStoredForm(t *testing.T) {
	k := ring(t)
	a, err := gcm(k.keys[1])
	if err != nil {
		t.Fatal(err)
	}
	nonce := []byte("twelve bytes")
	stored := "v1." + base64.StdEncoding.EncodeToString(a.Seal(nonce, nonce, []byte("hello"), []byte("request:7:body")))
	if got, err := k.Open("request:7:body", stored); err != nil || string(got) != "hello" {
		t.Fatalf("%q, %v", got, err)
	}
	sealed, _ := k.Seal("request:7:body", []byte("hello"))
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, "v1."))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.Open(nil, raw[:12], raw[12:], []byte("request:7:body")); err != nil || string(got) != "hello" {
		t.Fatalf("%q, %v", got, err)
	}
	if Version(sealed) != 1 {
		t.Fatalf("version %d", Version(sealed))
	}
}

func BenchmarkSealOpen4MB(b *testing.B) {
	k := ring(b)
	plain := bytes.Repeat([]byte("x"), 4<<20)
	b.SetBytes(int64(len(plain)))
	b.ReportAllocs()
	for b.Loop() {
		sealed, err := k.Seal("request:1:body", plain)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := k.Open("request:1:body", sealed); err != nil {
			b.Fatal(err)
		}
	}
}
