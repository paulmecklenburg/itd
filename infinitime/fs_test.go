package infinitime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"go.elara.ws/itd/internal/fsproto"
)

// mockFSService emulates InfiniTime's FSService READ / READ_PACING behavior,
// including resetting the active filepath once chunkoff+chunklen >= totallen
// and returning ATT error 0x0e (BLE_ATT_ERR_UNLIKELY) if READ_PACING is sent
// when no filepath is active.
type mockFSService struct {
	files        map[string][]byte
	activePath   string
	hasActive    bool
	maxReadChunk uint32
	notifyQueue  [][]byte
	pacingCalls  int
}

func (m *mockFSService) writeReq(opcode fsproto.FSReqOpcode, req any) error {
	switch opcode {
	case fsproto.ReadFileHeaderOpcode:
		r := req.(fsproto.ReadFileHeaderRequest)
		m.activePath = r.Path
		m.hasActive = true
		m.enqueueReadChunk(r.Offset, r.ReadLen)
		return nil
	case fsproto.ReadFileOpcode:
		m.pacingCalls++
		if !m.hasActive {
			return errors.New("Operation failed with ATT error: 0x0e")
		}
		r := req.(fsproto.ReadFileRequest)
		m.enqueueReadChunk(r.Offset, r.ReadLen)
		return nil
	default:
		return errors.New("unsupported mock opcode")
	}
}

func (m *mockFSService) enqueueReadChunk(offset, readLen uint32) {
	data, ok := m.files[m.activePath]
	if !ok {
		m.hasActive = false
		m.notifyQueue = append(m.notifyQueue, encodeReadResp(-2, offset, 0, nil))
		return
	}

	totalLen := uint32(len(data))
	var remaining uint32
	if offset < totalLen {
		remaining = totalLen - offset
	}
	toRead := readLen
	if remaining < toRead {
		toRead = remaining
	}
	if m.maxReadChunk > 0 && m.maxReadChunk < toRead {
		toRead = m.maxReadChunk
	}

	chunk := data[offset : offset+toRead]
	if offset+toRead >= totalLen {
		m.hasActive = false
	}
	m.notifyQueue = append(m.notifyQueue, encodeReadResp(0x01, offset, totalLen, chunk))
}

func (m *mockFSService) awaitNotify() ([]byte, error) {
	if len(m.notifyQueue) == 0 {
		return nil, errors.New("no notification queued")
	}
	pkt := m.notifyQueue[0]
	m.notifyQueue = m.notifyQueue[1:]
	return pkt, nil
}

func encodeReadResp(status int8, offset, fileSize uint32, data []byte) []byte {
	buf := &bytes.Buffer{}
	buf.WriteByte(byte(fsproto.ReadFileResp))
	buf.WriteByte(byte(status))
	buf.Write([]byte{0x00, 0x00})
	_ = binary.Write(buf, binary.LittleEndian, offset)
	_ = binary.Write(buf, binary.LittleEndian, fileSize)
	_ = binary.Write(buf, binary.LittleEndian, uint32(len(data)))
	buf.Write(data)
	return buf.Bytes()
}

type mockReader struct {
	file *File
	mtu  uint32
	svc  *mockFSService
}

func (r *mockReader) Read(p []byte) (int, error) {
	if r.file.closed {
		return 0, fsproto.ErrFileClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	return r.file.readFrom(p, r.mtu, r.svc.writeReq, r.svc.awaitNotify)
}

func makePattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + 7) & 0xff)
	}
	return b
}

func TestFileReadStopsAtEOFWithoutExtraPacing(t *testing.T) {
	const mtu = 236
	const copyBufSize = 32 * 1024

	cases := []struct {
		name string
		size int
	}{
		{name: "empty", size: 0},
		{name: "single_chunk", size: 17},
		{name: "exact_mtu", size: mtu},
		{name: "multi_chunk_small", size: 1000},
		{name: "exact_multiple_of_mtu", size: mtu * 4},
		{name: "exact_copy_buffer", size: copyBufSize},
		{name: "larger_than_copy_buffer", size: copyBufSize + 500},
		{name: "two_copy_buffers_exact", size: copyBufSize * 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := makePattern(tc.size)
			svc := &mockFSService{
				files:        map[string][]byte{"/test.bin": want},
				maxReadChunk: 240,
			}

			var lastTransferred, lastTotal uint32
			fl := &File{
				path:     "/test.bin",
				readOnly: true,
				ProgressFunc: func(transferred, total uint32) {
					lastTransferred = transferred
					lastTotal = total
				},
			}

			r := &mockReader{file: fl, mtu: mtu, svc: svc}
			var dst bytes.Buffer
			n, err := io.Copy(&dst, r)
			if err != nil {
				t.Fatalf("io.Copy failed: %v", err)
			}
			if int(n) != len(want) {
				t.Fatalf("copied %d bytes, want %d", n, len(want))
			}
			if !bytes.Equal(dst.Bytes(), want) {
				t.Fatalf("copied content mismatch")
			}
			if tc.size > 0 && (lastTransferred != uint32(tc.size) || lastTotal != uint32(tc.size)) {
				t.Fatalf("final progress = (%d, %d), want (%d, %d)", lastTransferred, lastTotal, tc.size, tc.size)
			}

			// Subsequent Read at EOF should return (0, io.EOF) cleanly.
			buf := make([]byte, 64)
			n2, err := r.Read(buf)
			if n2 != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("post-EOF Read = (%d, %v), want (0, io.EOF)", n2, err)
			}
		})
	}
}

func TestFileReadMissingFileReturnsError(t *testing.T) {
	svc := &mockFSService{
		files:        map[string][]byte{},
		maxReadChunk: 240,
	}
	fl := &File{path: "/does-not-exist", readOnly: true}
	buf := make([]byte, 256)

	n, err := fl.readFrom(buf, 236, svc.writeReq, svc.awaitNotify)
	if n != 0 {
		t.Fatalf("read %d bytes, want 0", n)
	}
	var fsErr fsproto.Error
	if !errors.As(err, &fsErr) || fsErr.Code != -2 {
		t.Fatalf("got err %v, want fsproto.Error{-2}", err)
	}
}

func TestFileReadTruncatedPacketReturnsError(t *testing.T) {
	fl := &File{path: "/trunc.bin", readOnly: true}
	buf := make([]byte, 256)

	// Header claims ChunkLen=10, but payload only has 3 bytes.
	pkt := &bytes.Buffer{}
	pkt.WriteByte(byte(fsproto.ReadFileResp))
	pkt.WriteByte(0x01)
	pkt.Write([]byte{0x00, 0x00})
	_ = binary.Write(pkt, binary.LittleEndian, uint32(0))
	_ = binary.Write(pkt, binary.LittleEndian, uint32(10))
	_ = binary.Write(pkt, binary.LittleEndian, uint32(10))
	pkt.Write([]byte{1, 2, 3})

	n, err := fl.readFrom(
		buf,
		236,
		func(fsproto.FSReqOpcode, any) error { return nil },
		func() ([]byte, error) { return pkt.Bytes(), nil },
	)
	if n != 0 || err == nil {
		t.Fatalf("expected error on truncated response, got (%d, %v)", n, err)
	}
}
