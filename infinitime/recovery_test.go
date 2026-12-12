package infinitime

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tinygo.org/x/bluetooth"
)

func writeTestZip(t *testing.T, files map[string][]byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "dfu.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("file close: %v", err)
	}
	return p
}

func TestExtractDFUArchive(t *testing.T) {
	t.Run("manifest.json selects files", func(t *testing.T) {
		zipPath := writeTestZip(t, map[string][]byte{
			"manifest.json": []byte(`{"manifest":{"application":{"bin_file":"fw/app.bin","dat_file":"fw/app.dat"}}}`),
			"fw/app.dat":    []byte{1, 2, 3, 4},
			"fw/app.bin":    []byte{5, 6, 7, 8, 9},
			"other.bin":     []byte{99, 99},
		})
		initPkt, fw, err := ExtractDFUArchive(zipPath)
		if err != nil {
			t.Fatalf("ExtractDFUArchive failed: %v", err)
		}
		if !bytes.Equal(initPkt, []byte{1, 2, 3, 4}) {
			t.Fatalf("initPkt = %x, want 01020304", initPkt)
		}
		if !bytes.Equal(fw, []byte{5, 6, 7, 8, 9}) {
			t.Fatalf("fw = %x, want 0506070809", fw)
		}
	})

	t.Run("fallback without manifest.json", func(t *testing.T) {
		zipPath := writeTestZip(t, map[string][]byte{
			"image.dat": []byte{0xaa, 0xbb},
			"image.bin": []byte{0x11, 0x22, 0x33},
		})
		initPkt, fw, err := ExtractDFUArchive(zipPath)
		if err != nil {
			t.Fatalf("ExtractDFUArchive failed: %v", err)
		}
		if !bytes.Equal(initPkt, []byte{0xaa, 0xbb}) || !bytes.Equal(fw, []byte{0x11, 0x22, 0x33}) {
			t.Fatalf("unexpected fallback extraction: init=%x fw=%x", initPkt, fw)
		}
	})

	t.Run("missing dat returns error", func(t *testing.T) {
		zipPath := writeTestZip(t, map[string][]byte{
			"image.bin": []byte{0x11, 0x22},
		})
		if _, _, err := ExtractDFUArchive(zipPath); err == nil {
			t.Fatal("expected error when .dat is missing")
		}
	})

	t.Run("missing manifest target returns error", func(t *testing.T) {
		zipPath := writeTestZip(t, map[string][]byte{
			"manifest.json": []byte(`{"manifest":{"application":{"bin_file":"missing.bin","dat_file":"image.dat"}}}`),
			"image.dat":     []byte{0xaa},
		})
		if _, _, err := ExtractDFUArchive(zipPath); err == nil {
			t.Fatal("expected error when manifest bin_file is missing")
		}
	})
}

// mockDFUTransport emulates InfiniTime's DfuService state machine.
type mockDFUTransport struct {
	t *testing.T

	hasRevision bool
	revision    uint16

	notifying      bool
	notifyCh       chan []byte
	disconnectCh   chan struct{}
	state          string
	expectedSize   uint32
	receivedInit   []byte
	receivedFW     []byte
	prnInterval    uint8
	packetsRecv    uint32
	failValidate   bool
	disconnectAt   uint32 // if >0, drop connection once bytesReceived >= disconnectAt
	prnAtExactEnd  bool   // older firmware sends 0x11 PRN even on exact multiple before 10 03 01
	errOnActivate  error
	corruptPRNByte bool
}

func newMockDFUTransport(t *testing.T) *mockDFUTransport {
	return &mockDFUTransport{
		t:            t,
		hasRevision:  true,
		revision:     0x0008,
		notifyCh:     make(chan []byte, 64),
		disconnectCh: make(chan struct{}),
		state:        "idle",
	}
}

func (m *mockDFUTransport) ReadRevision(context.Context) (uint16, bool) {
	return m.revision, m.hasRevision
}

func (m *mockDFUTransport) StartNotify(context.Context) (<-chan []byte, <-chan struct{}, func(), error) {
	m.notifying = true
	return m.notifyCh, m.disconnectCh, func() { m.notifying = false }, nil
}

func (m *mockDFUTransport) WriteControl(_ context.Context, data []byte) error {
	if !m.notifying {
		m.t.Errorf("WriteControl(%x) called before StartNotify!", data)
		return errors.New("notifications not enabled")
	}
	if len(data) == 0 {
		return errors.New("empty control write")
	}

	switch data[0] {
	case 0x01: // Start DFU
		if len(data) != 2 || data[1] != 0x04 {
			return errors.New("expected start application DFU (01 04)")
		}
		m.state = "start"
	case 0x02: // Init DFU Parameters
		if m.state != "init" {
			return errors.New("init command outside init state")
		}
		if len(data) >= 2 && data[1] == 0x01 {
			m.notifyCh <- []byte{0x10, 0x02, 0x01}
		}
	case 0x08: // Packet Receipt Notification Request
		if len(data) < 2 {
			return errors.New("short PRN request")
		}
		m.prnInterval = data[1]
	case 0x03: // Receive Firmware Image
		if m.state != "init" {
			return errors.New("receive fw outside init state")
		}
		m.state = "data"
	case 0x04: // Validate Firmware
		if m.state != "validate" {
			return errors.New("validate outside validate state")
		}
		if m.failValidate {
			m.notifyCh <- []byte{0x10, 0x04, 0x05}
		} else {
			m.state = "validated"
			m.notifyCh <- []byte{0x10, 0x04, 0x01}
		}
	case 0x05: // Activate and Reset
		if m.state != "validated" {
			return errors.New("activate outside validated state")
		}
		m.state = "rebooted"
		closeChanIfOpen(m.disconnectCh)
		if m.errOnActivate != nil {
			return m.errOnActivate
		}
	default:
		return errors.New("unknown DFU opcode")
	}
	return nil
}

func (m *mockDFUTransport) WritePacket(_ context.Context, data []byte) error {
	if len(data) > 20 {
		m.t.Errorf("WritePacket length %d exceeds 20-byte ATT MTU payload", len(data))
	}
	switch m.state {
	case "start":
		if len(data) != 12 {
			return errors.New("expected 12-byte size packet")
		}
		m.expectedSize = binary.LittleEndian.Uint32(data[8:12])
		m.state = "init"
		m.notifyCh <- []byte{0x10, 0x01, 0x01}
	case "init":
		m.receivedInit = append(m.receivedInit, data...)
	case "data":
		m.packetsRecv++
		m.receivedFW = append(m.receivedFW, data...)
		bytesRecv := uint32(len(m.receivedFW))
		if m.disconnectAt > 0 && bytesRecv >= m.disconnectAt {
			closeChanIfOpen(m.disconnectCh)
			return nil
		}
		if m.prnInterval > 0 && (m.packetsRecv%uint32(m.prnInterval)) == 0 && (m.prnAtExactEnd || bytesRecv != m.expectedSize) {
			reported := bytesRecv
			if m.corruptPRNByte {
				reported -= 20
			}
			pkt := make([]byte, 5)
			pkt[0] = 0x11
			binary.LittleEndian.PutUint32(pkt[1:5], reported)
			m.notifyCh <- pkt
		}
		if bytesRecv == m.expectedSize {
			m.state = "validate"
			m.notifyCh <- []byte{0x10, 0x03, 0x01}
		}
	default:
		return errors.New("packet write in invalid state")
	}
	return nil
}

func TestRunRecoveryDFU(t *testing.T) {
	initPkt := makePattern(14)

	t.Run("non-multiple of PRN burst with disconnect on activate", func(t *testing.T) {
		fw := makePattern(555)
		tr := newMockDFUTransport(t)
		tr.errOnActivate = errors.New("org.bluez.Error.Failed: Not connected")

		var lastSent, lastRecv, lastTotal uint32
		res, err := runRecoveryDFU(context.Background(), tr, RecoveryDFUOptions{
			InitPacket:      initPkt,
			FirmwareImage:   fw,
			ReceiveInterval: 10,
			ProgressFunc: func(sent, received, total uint32) {
				lastSent, lastRecv, lastTotal = sent, received, total
			},
		})
		if err != nil {
			t.Fatalf("runRecoveryDFU failed: %v", err)
		}
		if !res.HasRevision || res.Revision != 0x0008 {
			t.Fatalf("revision = (%v, 0x%04x), want (true, 0x0008)", res.HasRevision, res.Revision)
		}
		if res.BytesTransferred != uint32(len(fw)) {
			t.Fatalf("BytesTransferred = %d, want %d", res.BytesTransferred, len(fw))
		}
		if !bytes.Equal(tr.receivedInit, initPkt) {
			t.Fatalf("init packet mismatch")
		}
		if !bytes.Equal(tr.receivedFW, fw) {
			t.Fatalf("firmware bytes mismatch")
		}
		if tr.state != "rebooted" {
			t.Fatalf("watch state = %q, want rebooted", tr.state)
		}
		if lastSent != uint32(len(fw)) || lastRecv != uint32(len(fw)) || lastTotal != uint32(len(fw)) {
			t.Fatalf("final progress = (%d, %d, %d), want all %d", lastSent, lastRecv, lastTotal, len(fw))
		}
	})

	t.Run("exact multiple of PRN burst without final PRN", func(t *testing.T) {
		fw := makePattern(400) // 20 packets = 2 * PRN(10)
		tr := newMockDFUTransport(t)
		tr.hasRevision = false

		res, err := runRecoveryDFU(context.Background(), tr, RecoveryDFUOptions{
			InitPacket:      initPkt,
			FirmwareImage:   fw,
			ReceiveInterval: 10,
		})
		if err != nil {
			t.Fatalf("runRecoveryDFU failed: %v", err)
		}
		if res.HasRevision {
			t.Fatalf("expected HasRevision=false when revision characteristic absent")
		}
		if !bytes.Equal(tr.receivedFW, fw) || tr.state != "rebooted" {
			t.Fatalf("transfer failed: len=%d state=%q", len(tr.receivedFW), tr.state)
		}
	})

	t.Run("exact multiple of PRN burst with legacy PRN before completion", func(t *testing.T) {
		fw := makePattern(400)
		tr := newMockDFUTransport(t)
		tr.prnAtExactEnd = true

		if _, err := runRecoveryDFU(context.Background(), tr, RecoveryDFUOptions{
			InitPacket:      initPkt,
			FirmwareImage:   fw,
			ReceiveInterval: 10,
		}); err != nil {
			t.Fatalf("runRecoveryDFU failed: %v", err)
		}
		if !bytes.Equal(tr.receivedFW, fw) || tr.state != "rebooted" {
			t.Fatalf("transfer failed: len=%d state=%q", len(tr.receivedFW), tr.state)
		}
	})

	t.Run("CRC validation failure reports clear error", func(t *testing.T) {
		fw := makePattern(250)
		tr := newMockDFUTransport(t)
		tr.failValidate = true

		_, err := runRecoveryDFU(context.Background(), tr, RecoveryDFUOptions{
			InitPacket:      initPkt,
			FirmwareImage:   fw,
			ReceiveInterval: 10,
		})
		if err == nil || !strings.Contains(err.Error(), "CRC error") {
			t.Fatalf("expected CRC error, got %v", err)
		}
	})

	t.Run("PRN byte mismatch fails", func(t *testing.T) {
		fw := makePattern(400)
		tr := newMockDFUTransport(t)
		tr.corruptPRNByte = true

		_, err := runRecoveryDFU(context.Background(), tr, RecoveryDFUOptions{
			InitPacket:      initPkt,
			FirmwareImage:   fw,
			ReceiveInterval: 10,
		})
		if err == nil || !strings.Contains(err.Error(), "mismatch") {
			t.Fatalf("expected PRN mismatch error, got %v", err)
		}
	})

	t.Run("unexpected disconnect mid-transfer fails promptly", func(t *testing.T) {
		fw := makePattern(600)
		tr := newMockDFUTransport(t)
		tr.disconnectAt = 200

		_, err := runRecoveryDFU(context.Background(), tr, RecoveryDFUOptions{
			InitPacket:      initPkt,
			FirmwareImage:   fw,
			ReceiveInterval: 10,
			ResponseTimeout: 2 * time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "disconnected") {
			t.Fatalf("expected disconnect error, got %v", err)
		}
	})
}

func TestDevicePauseSuppressesExternalConnect(t *testing.T) {
	d := &Device{
		opts: Options{
			AutoReconnect: func() bool { return false },
		},
		disconnectCh: make(chan struct{}),
		charCache:    map[btChar]*bluetooth.DeviceCharacteristic{},
		notifierMap:  map[btChar]notifier{},
	}
	d.started.Store(true)

	if err := d.Pause(); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	if !d.IsPaused() {
		t.Fatal("expected IsPaused() == true after Pause()")
	}

	// ConnectTo must fail while paused.
	if _, err := d.ConnectTo(context.Background(), "AA:BB:CC:DD:EE:FF"); err == nil {
		t.Fatal("expected ConnectTo to fail while device is paused")
	}

	// External BlueZ connect event must be ignored while paused.
	addr, err := addressFromMAC("AA:BB:CC:DD:EE:FF")
	if err != nil {
		t.Fatalf("addressFromMAC: %v", err)
	}
	d.handleConnectionChange(addr, "AA:BB:CC:DD:EE:FF", true, true, true)
	d.connStateMtx.Lock()
	pending := d.pendingExternalMAC
	d.connStateMtx.Unlock()
	if pending != "" {
		t.Fatalf("expected pendingExternalMAC to remain empty while paused, got %q", pending)
	}

	if err := d.Resume(); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if d.IsPaused() {
		t.Fatal("expected IsPaused() == false after Resume()")
	}
}
