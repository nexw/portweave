package protocol

import (
	"bufio"
	"bytes"
	"io"
	"testing"
)

func TestHeaderRoundTripAndPayloadPreservation(t *testing.T) {
	for _, id := range []uint64{1, 80, 443, 8080, 65535} {
		var b bytes.Buffer
		if err := WriteHeader(&b, id); err != nil {
			t.Fatal(err)
		}
		b.WriteString("payload")
		r := bufio.NewReader(&b)
		got, err := ReadHeader(r)
		if err != nil || got != id {
			t.Fatal(got, err)
		}
		rest, _ := io.ReadAll(r)
		if string(rest) != "payload" {
			t.Fatal("lost buffered bytes")
		}
	}
}
func TestHeaderRejectsInvalidInputs(t *testing.T) {
	for _, b := range [][]byte{{}, {2, 1}, {1, 0}, {1, 0x80}, {1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 1}} {
		if _, err := ReadHeader(bufio.NewReader(bytes.NewReader(b))); err == nil {
			t.Fatalf("accepted %x", b)
		}
	}
}
func FuzzReadHeader(f *testing.F) {
	f.Add([]byte{1, 0x90, 0x3f})
	f.Add([]byte{2, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		id, err := ReadHeader(bufio.NewReader(bytes.NewReader(b)))
		if err == nil && (id == 0 || id > 65535) {
			t.Fatal("invalid ID accepted")
		}
	})
}
