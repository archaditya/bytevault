package worker

import (
	"bytes"
	"io"
	"testing"
)

func TestBoundedBufferConsumesOverflowAndRetainsPrefix(t *testing.T) {
	buffer := &boundedBuffer{limit: 4}
	for _, chunk := range []string{"ab", "cdef", "ghi"} {
		n, err := buffer.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("short write: n=%d err=%v", n, err)
		}
	}
	if string(buffer.data) != "abcd" || !buffer.truncated {
		t.Fatalf("unexpected diagnostic prefix: %q truncated=%v", buffer.data, buffer.truncated)
	}
}

func TestBoundedBufferPrefixDoesNotTruncateCopiedPDF(t *testing.T) {
	source := bytes.Repeat([]byte("%PDF-test-data"), 1000)
	prefix := &boundedBuffer{limit: 1024}
	var destination bytes.Buffer
	n, err := io.Copy(&destination, io.TeeReader(bytes.NewReader(source), prefix))
	if err != nil || n != int64(len(source)) || !bytes.Equal(destination.Bytes(), source) {
		t.Fatalf("prefix diagnostics truncated input: bytes=%d err=%v", n, err)
	}
	if len(prefix.data) != 1024 || !prefix.truncated {
		t.Fatal("diagnostics are not bounded")
	}
}
