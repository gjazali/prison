package protocol

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestDatagramRoundTrip(t *testing.T) {
	var wire bytes.Buffer
	want := [][]byte{
		[]byte("hello"),
		{},
		[]byte("world-12345"),
	}
	for _, payload := range want {
		if err := WriteDatagram(&wire, payload); err != nil {
			t.Fatalf("WriteDatagram(%q): %v", payload, err)
		}
	}
	scratch := make([]byte, 64)
	for i, expected := range want {
		got, err := ReadDatagram(&wire, scratch)
		if err != nil {
			t.Fatalf("ReadDatagram #%d: %v", i, err)
		}
		if !bytes.Equal(got, expected) {
			t.Fatalf("ReadDatagram #%d = %q, want %q", i, got, expected)
		}
	}
	if _, err := ReadDatagram(&wire, scratch); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadDatagram at EOF = %v, want io.EOF", err)
	}
}

func TestDatagramValidation(t *testing.T) {
	tooBig := make([]byte, MaxDatagramBytes+1)
	if err := WriteDatagram(io.Discard, tooBig); err == nil {
		t.Fatal("WriteDatagram accepted oversized payload")
	}
	oversizedFrame := []byte{0xff, 0xff}
	if _, err := ReadDatagram(bytes.NewReader(oversizedFrame), nil); err == nil {
		t.Fatal("ReadDatagram accepted oversized header")
	}
	truncated := []byte{0x00, 0x05, 'a', 'b'}
	if _, err := ReadDatagram(bytes.NewReader(truncated), nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("ReadDatagram(truncated) = %v, want io.ErrUnexpectedEOF", err)
	}
}
