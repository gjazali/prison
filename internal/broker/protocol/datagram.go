package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MaxDatagramBytes matches the largest payload of an IPv4 UDP packet.
const MaxDatagramBytes = 65507

func WriteDatagram(writer io.Writer, payload []byte) error {
	if len(payload) > MaxDatagramBytes {
		return fmt.Errorf("datagram size %d exceeds %d bytes",
			len(payload), MaxDatagramBytes)
	}
	frame := make([]byte, 2+len(payload))
	binary.BigEndian.PutUint16(frame[:2], uint16(len(payload)))
	copy(frame[2:], payload)
	_, err := writer.Write(frame)
	return err
}

// ReadDatagram returns `io.EOF` when the stream ends cleanly between frames.
func ReadDatagram(reader io.Reader, buffer []byte) ([]byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	length := int(binary.BigEndian.Uint16(header[:]))
	if length > MaxDatagramBytes {
		return nil, fmt.Errorf("datagram size %d exceeds %d bytes",
			length, MaxDatagramBytes)
	}
	if length == 0 {
		return buffer[:0], nil
	}
	if len(buffer) < length {
		buffer = make([]byte, length)
	}
	payload := buffer[:length]
	if _, err := io.ReadFull(reader, payload); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return payload, nil
}
