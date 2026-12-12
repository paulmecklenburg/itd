package infinitime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

const (
	dfuServiceUUIDStr      = "00001530-1212-efde-1523-785feabcd123"
	dfuControlPointUUIDStr = "00001531-1212-efde-1523-785feabcd123"
	dfuPacketUUIDStr       = "00001532-1212-efde-1523-785feabcd123"
	dfuRevisionUUIDStr     = "00001534-1212-efde-1523-785feabcd123"

	DefaultRecoveryPacketDelay     = 5 * time.Millisecond
	defaultRecoveryScanTimeout     = 20 * time.Second
	defaultRecoveryScanSettle      = 3 * time.Second
	defaultRecoveryConnectTimeout  = 15 * time.Second
	defaultRecoveryResolveTimeout  = 15 * time.Second
	defaultRecoveryResponseTimeout = 30 * time.Second
)

// RecoveryDFUOptions configures an unpaired Legacy DFU flash for a PineTime
// running InfiniTime recovery firmware.
type RecoveryDFUOptions struct {
	Adapter         string
	Address         string
	InitPacket      []byte
	FirmwareImage   []byte
	SegmentSize     int
	ReceiveInterval uint8
	PacketDelay     time.Duration
	ScanTimeout     time.Duration
	ScanSettle      time.Duration
	ConnectTimeout  time.Duration
	ResolveTimeout  time.Duration
	ResponseTimeout time.Duration

	StatusFunc   func(msg string)
	ProgressFunc func(sent, received, total uint32)
}

// RecoveryResult describes the outcome of a recovery DFU flash.
type RecoveryResult struct {
	Address          string
	Revision         uint16
	HasRevision      bool
	BytesTransferred uint32
}

type dfuTransport interface {
	StartNotify(ctx context.Context) (notifyCh <-chan []byte, disconnectCh <-chan struct{}, stop func(), err error)
	WriteControl(ctx context.Context, data []byte) error
	WritePacket(ctx context.Context, data []byte) error
	ReadRevision(ctx context.Context) (uint16, bool)
}

func (o *RecoveryDFUOptions) applyDefaults() {
	if o.Adapter == "" {
		o.Adapter = "hci0"
	}
	if o.SegmentSize <= 0 {
		o.SegmentSize = dfuSegmentSize
	}
	if o.ReceiveInterval == 0 {
		o.ReceiveInterval = dfuPktRecvInterval
	}
	if o.PacketDelay < 0 {
		o.PacketDelay = 0
	}
	if o.ScanTimeout <= 0 {
		o.ScanTimeout = defaultRecoveryScanTimeout
	}
	if o.ScanSettle <= 0 {
		o.ScanSettle = defaultRecoveryScanSettle
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = defaultRecoveryConnectTimeout
	}
	if o.ResolveTimeout <= 0 {
		o.ResolveTimeout = defaultRecoveryResolveTimeout
	}
	if o.ResponseTimeout <= 0 {
		o.ResponseTimeout = defaultRecoveryResponseTimeout
	}
}

func (o RecoveryDFUOptions) emitStatus(msg string) {
	if o.StatusFunc != nil {
		o.StatusFunc(msg)
	}
}

// runRecoveryDFU executes the Nordic Legacy DFU protocol over a transport with
// notifications subscribed up front, conservative 20-byte WRITE_NO_RSP packets,
// PRN flow control, optional inter-packet pacing, and disconnect tolerance on
// Activate & Reset (0x05).
func runRecoveryDFU(ctx context.Context, tr dfuTransport, opts RecoveryDFUOptions) (RecoveryResult, error) {
	var res RecoveryResult

	if len(opts.InitPacket) == 0 {
		return res, errors.New("dfu init packet is empty")
	}
	if len(opts.FirmwareImage) == 0 {
		return res, errors.New("dfu firmware image is empty")
	}

	opts.applyDefaults()

	if rev, ok := tr.ReadRevision(ctx); ok {
		res.Revision = rev
		res.HasRevision = true
		opts.emitStatus(fmt.Sprintf("DFU service revision: 0x%04x", rev))
	}

	// Subscribe to Control Point (1531) notifications BEFORE sending Start DFU (0x01).
	notifyCh, disconnectCh, stopNotify, err := tr.StartNotify(ctx)
	if err != nil {
		return res, fmt.Errorf("subscribe to DFU control point notifications: %w", err)
	}
	defer stopNotify()

	totalSize := uint32(len(opts.FirmwareImage))

	opts.emitStatus("Starting DFU and erasing target flash...")
	if err := tr.WriteControl(ctx, dfuCmdStart); err != nil {
		return res, fmt.Errorf("send start DFU command: %w", err)
	}

	sizePacket := make([]byte, 8, 12)
	sizePacket = binary.LittleEndian.AppendUint32(sizePacket, totalSize)
	if err := tr.WritePacket(ctx, sizePacket); err != nil {
		return res, fmt.Errorf("send firmware size packet: %w", err)
	}

	if err := awaitRecoveryDFUStatus(ctx, notifyCh, disconnectCh, opts.ResponseTimeout, 0x01); err != nil {
		return res, fmt.Errorf("start DFU response: %w", err)
	}

	opts.emitStatus("Sending DFU init packet...")
	if err := tr.WriteControl(ctx, dfuCmdRecvInitPkt); err != nil {
		return res, fmt.Errorf("send receive init packet command: %w", err)
	}

	for off := 0; off < len(opts.InitPacket); off += opts.SegmentSize {
		end := off + opts.SegmentSize
		if end > len(opts.InitPacket) {
			end = len(opts.InitPacket)
		}
		if err := tr.WritePacket(ctx, opts.InitPacket[off:end]); err != nil {
			return res, fmt.Errorf("send init packet data: %w", err)
		}
		if end < len(opts.InitPacket) && opts.PacketDelay > 0 {
			if err := sleepCtx(ctx, opts.PacketDelay); err != nil {
				return res, err
			}
		}
	}

	if err := tr.WriteControl(ctx, dfuCmdInitPktComplete); err != nil {
		return res, fmt.Errorf("send init packet complete command: %w", err)
	}

	if err := awaitRecoveryDFUStatus(ctx, notifyCh, disconnectCh, opts.ResponseTimeout, 0x02); err != nil {
		return res, fmt.Errorf("init packet response: %w", err)
	}

	// Enable Packet Receipt Notifications (0x08, uint16 LE).
	prnCmd := []byte{0x08, opts.ReceiveInterval, 0x00}
	if err := tr.WriteControl(ctx, prnCmd); err != nil {
		return res, fmt.Errorf("set packet receipt interval: %w", err)
	}

	if err := tr.WriteControl(ctx, dfuCmdRecvFirmware); err != nil {
		return res, fmt.Errorf("send receive firmware command: %w", err)
	}

	opts.emitStatus(fmt.Sprintf("Transferring firmware (%d bytes, PRN=%d, chunk=%dB)...", totalSize, opts.ReceiveInterval, opts.SegmentSize))

	var (
		chunksSinceReceipt uint8
		bytesSent          uint32
		receivedSuccess    bool
	)

	for off := 0; off < len(opts.FirmwareImage); off += opts.SegmentSize {
		end := off + opts.SegmentSize
		if end > len(opts.FirmwareImage) {
			end = len(opts.FirmwareImage)
		}
		chunk := opts.FirmwareImage[off:end]

		if err := tr.WritePacket(ctx, chunk); err != nil {
			return res, fmt.Errorf("write firmware packet at offset %d: %w", bytesSent, err)
		}

		bytesSent += uint32(len(chunk))
		chunksSinceReceipt++

		if chunksSinceReceipt == opts.ReceiveInterval {
			data, err := awaitRecoveryNotification(ctx, notifyCh, disconnectCh, opts.ResponseTimeout)
			if err != nil {
				return res, fmt.Errorf("await PRN at %d/%d bytes: %w", bytesSent, totalSize, err)
			}

			if bytes.HasPrefix(data, dfuResponseRecvFwImgSuccess) {
				receivedSuccess = true
				break
			}
			if len(data) >= 3 && data[0] == 0x10 {
				return res, formatDFUResponseError(data)
			}
			if len(data) < 5 || data[0] != 0x11 {
				return res, fmt.Errorf("unexpected DFU notification %x (expected PRN 11 or %x)", data, dfuResponseRecvFwImgSuccess)
			}

			acked := binary.LittleEndian.Uint32(data[1:5])
			if acked != bytesSent {
				return res, fmt.Errorf("DFU packet receipt mismatch: sent %d bytes, watch acknowledged %d", bytesSent, acked)
			}
			if opts.ProgressFunc != nil {
				opts.ProgressFunc(bytesSent, acked, totalSize)
			}
			chunksSinceReceipt = 0
		} else if end < len(opts.FirmwareImage) && opts.PacketDelay > 0 {
			if err := sleepCtx(ctx, opts.PacketDelay); err != nil {
				return res, err
			}
		}
	}

	for !receivedSuccess {
		data, err := awaitRecoveryNotification(ctx, notifyCh, disconnectCh, opts.ResponseTimeout)
		if err != nil {
			return res, fmt.Errorf("await firmware receive completion: %w", err)
		}
		if len(data) >= 5 && data[0] == 0x11 {
			acked := binary.LittleEndian.Uint32(data[1:5])
			if acked != bytesSent {
				return res, fmt.Errorf("DFU final packet receipt mismatch: sent %d bytes, watch acknowledged %d", bytesSent, acked)
			}
			if opts.ProgressFunc != nil {
				opts.ProgressFunc(bytesSent, acked, totalSize)
			}
			continue
		}
		if err := checkDFUStatusResponse(data, 0x03); err != nil {
			return res, fmt.Errorf("firmware receive completion: %w", err)
		}
		receivedSuccess = true
	}

	if opts.ProgressFunc != nil {
		opts.ProgressFunc(bytesSent, bytesSent, totalSize)
	}
	res.BytesTransferred = bytesSent

	opts.emitStatus("Validating firmware CRC...")
	if err := tr.WriteControl(ctx, dfuCmdValidate); err != nil {
		return res, fmt.Errorf("send validate command: %w", err)
	}
	if err := awaitRecoveryDFUStatus(ctx, notifyCh, disconnectCh, opts.ResponseTimeout, 0x04); err != nil {
		return res, fmt.Errorf("validate firmware response: %w", err)
	}

	opts.emitStatus("Activating firmware and rebooting watch...")
	// After sending Activate & Reset (0x05), the watch immediately reboots and drops
	// the BLE link. A disconnect or write error here is expected and treated as success.
	_ = tr.WriteControl(ctx, dfuCmdActivateReset)

	if disconnectCh != nil {
		rebootWait := time.NewTimer(500 * time.Millisecond)
		select {
		case <-disconnectCh:
		case <-rebootWait.C:
		case <-ctx.Done():
		}
		rebootWait.Stop()
	}

	return res, nil
}

func awaitRecoveryNotification(ctx context.Context, notifyCh <-chan []byte, disconnectCh <-chan struct{}, timeout time.Duration) ([]byte, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case data, ok := <-notifyCh:
		if !ok {
			return nil, errors.New("DFU notification stream closed")
		}
		return data, nil
	case <-disconnectCh:
		return nil, errors.New("watch disconnected during DFU")
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errors.New("DFU response timeout")
	}
}

func awaitRecoveryDFUStatus(ctx context.Context, notifyCh <-chan []byte, disconnectCh <-chan struct{}, timeout time.Duration, reqOp byte) error {
	data, err := awaitRecoveryNotification(ctx, notifyCh, disconnectCh, timeout)
	if err != nil {
		return err
	}
	return checkDFUStatusResponse(data, reqOp)
}

func checkDFUStatusResponse(data []byte, reqOp byte) error {
	if len(data) < 3 || data[0] != 0x10 || data[1] != reqOp {
		return fmt.Errorf("unexpected DFU response %x (expected 10%02x01)", data, reqOp)
	}
	if data[2] != 0x01 {
		return formatDFUResponseError(data)
	}
	return nil
}

func formatDFUResponseError(data []byte) error {
	if len(data) < 3 {
		return fmt.Errorf("unexpected DFU error response %x", data)
	}
	op := data[1]
	code := data[2]
	var desc string
	switch code {
	case 0x02:
		desc = "invalid state"
	case 0x03:
		desc = "not supported"
	case 0x04:
		desc = "data size exceeds limits"
	case 0x05:
		desc = "CRC error"
	case 0x06:
		desc = "operation failed"
	default:
		desc = fmt.Sprintf("error code 0x%02x", code)
	}
	return fmt.Errorf("DFU error for opcode 0x%02x: %s (%x)", op, desc, data)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
