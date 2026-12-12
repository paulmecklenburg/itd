//go:build linux

package infinitime

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

type recoveryCandidate struct {
	MAC  string
	Name string
	RSSI int16
}

func isRecoveryCandidateProps(props map[string]dbus.Variant) bool {
	if len(props) == 0 {
		return false
	}

	for _, key := range []string{"Name", "Alias"} {
		if v, ok := props[key]; ok {
			if s, ok := v.Value().(string); ok {
				s = strings.TrimSpace(s)
				if strings.EqualFold(s, "InfiniTime") || strings.EqualFold(s, "PineTime") {
					return true
				}
			}
		}
	}

	if v, ok := props["UUIDs"]; ok {
		if uuids, ok := v.Value().([]string); ok {
			for _, u := range uuids {
				if strings.EqualFold(strings.TrimSpace(u), dfuServiceUUIDStr) {
					return true
				}
			}
		}
	}

	return false
}

func extractCandidateInfo(fallbackMAC string, props map[string]dbus.Variant) recoveryCandidate {
	mac := fallbackMAC
	if v, ok := props["Address"]; ok {
		if s, ok := v.Value().(string); ok {
			if norm, err := NormalizeMAC(s); err == nil {
				mac = norm
			}
		}
	}
	name := ""
	if v, ok := props["Name"]; ok {
		if s, ok := v.Value().(string); ok {
			name = s
		}
	}
	if name == "" {
		if v, ok := props["Alias"]; ok {
			if s, ok := v.Value().(string); ok {
				name = s
			}
		}
	}
	var rssi int16
	if v, ok := props["RSSI"]; ok {
		if r, ok := v.Value().(int16); ok {
			rssi = r
		}
	}
	return recoveryCandidate{
		MAC:  mac,
		Name: name,
		RSSI: rssi,
	}
}

func hasActiveAdvertisementChange(changes map[string]dbus.Variant) bool {
	for _, key := range []string{"RSSI", "Name", "UUIDs", "ManufacturerData", "ServiceData", "TxPower"} {
		if _, ok := changes[key]; ok {
			return true
		}
	}
	return false
}

// RecoverFirmware flashes a PineTime running InfiniTime recovery firmware directly
// over BlueZ D-Bus without pairing/bonding and without touching any non-DFU GATT
// services. It removes any cached BlueZ device entry (bond + GATT handle cache)
// before freshly discovering, connecting unpaired, and running Legacy DFU.
func RecoverFirmware(ctx context.Context, opts RecoveryDFUOptions) (RecoveryResult, error) {
	var res RecoveryResult

	if ctx == nil {
		ctx = context.Background()
	}
	if len(opts.InitPacket) == 0 {
		return res, errors.New("dfu init packet is empty")
	}
	if len(opts.FirmwareImage) == 0 {
		return res, errors.New("dfu firmware image is empty")
	}

	opts.applyDefaults()
	adapterID := normAdapterID(opts.Adapter)

	var targetMAC string
	if strings.TrimSpace(opts.Address) != "" {
		norm, err := NormalizeMAC(opts.Address)
		if err != nil {
			return res, err
		}
		targetMAC = norm
	}

	conn, err := openPrivateSystemBus()
	if err != nil {
		return res, fmt.Errorf("connect to system D-Bus: %w", err)
	}
	defer conn.Close()

	adapterPath := dbus.ObjectPath("/org/bluez/" + adapterID)
	poweredVar, err := conn.Object("org.bluez", adapterPath).GetProperty("org.bluez.Adapter1.Powered")
	if err != nil {
		return res, fmt.Errorf("Bluetooth adapter %s unavailable: %w", adapterID, err)
	}
	if powered, ok := poweredVar.Value().(bool); ok && !powered {
		return res, fmt.Errorf("Bluetooth adapter %s is powered off", adapterID)
	}

	// Step 1: If no MAC was specified, scan for advertising InfiniTime/PineTime or DFU devices.
	if targetMAC == "" {
		opts.emitStatus(fmt.Sprintf("Scanning on %s for advertising InfiniTime/PineTime recovery device...", adapterID))
		cand, err := discoverUniqueRecoveryDevice(ctx, conn, adapterID, adapterPath, opts.ScanTimeout, opts.ScanSettle)
		if err != nil {
			return res, err
		}
		targetMAC = cand.MAC
		opts.emitStatus(fmt.Sprintf("Found recovery candidate %s (%s, RSSI %d)", cand.MAC, cand.Name, cand.RSSI))
	}
	res.Address = targetMAC

	// Step 2: Remove any existing BlueZ device entry to wipe stale bond/LTK and GATT handle cache.
	devicePath := bluezDevicePath(adapterID, targetMAC)
	opts.emitStatus(fmt.Sprintf("Clearing BlueZ bond & GATT cache for %s...", targetMAC))
	if err := removeBlueZDevice(ctx, conn, adapterPath, devicePath); err != nil {
		return res, fmt.Errorf("clear BlueZ cache for %s: %w", targetMAC, err)
	}
	if err := sleepCtx(ctx, 300*time.Millisecond); err != nil {
		return res, err
	}

	// Step 3: Run a fresh LE discovery until the target watch re-appears, then stop discovery.
	opts.emitStatus(fmt.Sprintf("Scanning for %s to re-appear...", targetMAC))
	if err := waitForBlueZDevice(ctx, conn, adapterID, adapterPath, devicePath, targetMAC, opts.ScanTimeout); err != nil {
		return res, fmt.Errorf("discover %s after cache clear: %w", targetMAC, err)
	}
	if err := sleepCtx(ctx, 200*time.Millisecond); err != nil {
		return res, err
	}

	// Step 4: Connect directly without Pair(), then wait for ServicesResolved == true.
	opts.emitStatus(fmt.Sprintf("Connecting unpaired to %s...", targetMAC))
	if err := connectUnpairedAndResolve(ctx, conn, devicePath, opts.ConnectTimeout, opts.ResolveTimeout); err != nil {
		_ = conn.Object("org.bluez", devicePath).Call("org.bluez.Device1.Disconnect", 0).Err
		return res, err
	}

	dfuCompleted := false
	defer func() {
		if !dfuCompleted {
			_ = conn.Object("org.bluez", devicePath).Call("org.bluez.Device1.Disconnect", 0).Err
		}
	}()

	// Step 5: Discover ONLY the Nordic Legacy DFU service and its characteristics.
	opts.emitStatus("Discovering Legacy DFU service (00001530-1212-efde-1523-785feabcd123)...")
	dfuChars, err := discoverBlueZDFUChars(conn, devicePath)
	if err != nil {
		return res, err
	}

	// Step 6: Run conservative Legacy DFU.
	tr := &bluezDFUTransport{
		conn:          conn,
		devicePath:    devicePath,
		ctrlPointPath: dfuChars.controlPoint,
		packetPath:    dfuChars.packet,
		revisionPath:  dfuChars.revision,
	}

	dfuRes, err := runRecoveryDFU(ctx, tr, opts)
	dfuRes.Address = targetMAC
	if err != nil {
		return dfuRes, err
	}

	dfuCompleted = true
	return dfuRes, nil
}

func openPrivateSystemBus() (*dbus.Conn, error) {
	conn, err := dbus.SystemBusPrivate()
	if err != nil {
		return nil, err
	}
	if err := conn.Auth(nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.Hello(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func startBlueZLEDiscovery(conn *dbus.Conn, adapterPath dbus.ObjectPath) (func(), error) {
	adapterObj := conn.Object("org.bluez", adapterPath)
	err := adapterObj.Call("org.bluez.Adapter1.SetDiscoveryFilter", 0, map[string]dbus.Variant{
		"Transport":     dbus.MakeVariant("le"),
		"DuplicateData": dbus.MakeVariant(true),
	}).Err
	if err != nil {
		_ = adapterObj.Call("org.bluez.Adapter1.SetDiscoveryFilter", 0, map[string]dbus.Variant{
			"Transport": dbus.MakeVariant("le"),
		}).Err
	}

	err = adapterObj.Call("org.bluez.Adapter1.StartDiscovery", 0).Err
	startedByUs := true
	if err != nil {
		var dbusErr dbus.Error
		if errors.As(err, &dbusErr) && dbusErr.Name == "org.bluez.Error.InProgress" {
			startedByUs = false
		} else {
			_ = adapterObj.Call("org.bluez.Adapter1.SetDiscoveryFilter", 0, map[string]dbus.Variant{}).Err
			return nil, fmt.Errorf("StartDiscovery: %w", err)
		}
	}

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			if startedByUs {
				_ = adapterObj.Call("org.bluez.Adapter1.StopDiscovery", 0).Err
			}
			_ = adapterObj.Call("org.bluez.Adapter1.SetDiscoveryFilter", 0, map[string]dbus.Variant{}).Err
		})
	}
	return stop, nil
}

func discoverUniqueRecoveryDevice(
	ctx context.Context,
	conn *dbus.Conn,
	adapterID string,
	adapterPath dbus.ObjectPath,
	timeout time.Duration,
	settle time.Duration,
) (recoveryCandidate, error) {
	if err := conn.AddMatchSignal(
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchInterface("org.freedesktop.DBus.ObjectManager"),
		dbus.WithMatchMember("InterfacesAdded"),
	); err != nil {
		return recoveryCandidate{}, err
	}
	defer conn.RemoveMatchSignal(
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchInterface("org.freedesktop.DBus.ObjectManager"),
		dbus.WithMatchMember("InterfacesAdded"),
	)

	if err := conn.AddMatchSignal(
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
	); err != nil {
		return recoveryCandidate{}, err
	}
	defer conn.RemoveMatchSignal(
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
	)

	sigCh := make(chan *dbus.Signal, 64)
	conn.Signal(sigCh)
	defer conn.RemoveSignal(sigCh)

	// Seed cached device properties so RSSI-only PropertiesChanged signals can still be matched.
	knownProps := make(map[dbus.ObjectPath]map[string]dbus.Variant)
	var objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object("org.bluez", dbus.ObjectPath("/")).Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objects); err == nil {
		for objPath, ifaces := range objects {
			if _, ok := macFromBlueZDevicePath(adapterID, string(objPath)); !ok {
				continue
			}
			if devProps, ok := ifaces["org.bluez.Device1"]; ok {
				cp := make(map[string]dbus.Variant, len(devProps))
				for k, v := range devProps {
					cp[k] = v
				}
				knownProps[objPath] = cp
			}
		}
	}

	stopDiscovery, err := startBlueZLEDiscovery(conn, adapterPath)
	if err != nil {
		return recoveryCandidate{}, err
	}
	defer stopDiscovery()

	found := make(map[string]recoveryCandidate)
	scanTimer := time.NewTimer(timeout)
	defer scanTimer.Stop()

	var settleTimer *time.Timer
	var settleCh <-chan time.Time
	defer func() {
		if settleTimer != nil {
			settleTimer.Stop()
		}
	}()

	recordCandidate := func(pathMAC string, props map[string]dbus.Variant) {
		if !isRecoveryCandidateProps(props) {
			return
		}
		cand := extractCandidateInfo(pathMAC, props)
		found[cand.MAC] = cand
		if settleTimer == nil {
			settleTimer = time.NewTimer(settle)
			settleCh = settleTimer.C
		}
	}

	for {
		select {
		case <-ctx.Done():
			return recoveryCandidate{}, ctx.Err()
		case <-settleCh:
			return selectSingleCandidate(found)
		case <-scanTimer.C:
			if len(found) > 0 {
				return selectSingleCandidate(found)
			}
			return recoveryCandidate{}, fmt.Errorf("no advertising InfiniTime/PineTime or Legacy DFU device found within %s", timeout)
		case sig, ok := <-sigCh:
			if !ok || sig == nil {
				return recoveryCandidate{}, errors.New("D-Bus signal channel closed during discovery")
			}
			switch sig.Name {
			case "org.freedesktop.DBus.ObjectManager.InterfacesAdded":
				if len(sig.Body) < 2 {
					continue
				}
				objPath, ok := sig.Body[0].(dbus.ObjectPath)
				if !ok {
					continue
				}
				pathMAC, isDev := macFromBlueZDevicePath(adapterID, string(objPath))
				if !isDev {
					continue
				}
				ifaces, ok := sig.Body[1].(map[string]map[string]dbus.Variant)
				if !ok {
					continue
				}
				devProps, ok := ifaces["org.bluez.Device1"]
				if !ok {
					continue
				}
				cp := make(map[string]dbus.Variant, len(devProps))
				for k, v := range devProps {
					cp[k] = v
				}
				knownProps[objPath] = cp
				recordCandidate(pathMAC, cp)

			case "org.freedesktop.DBus.Properties.PropertiesChanged":
				if len(sig.Body) < 2 {
					continue
				}
				pathMAC, isDev := macFromBlueZDevicePath(adapterID, string(sig.Path))
				if !isDev {
					continue
				}
				iface, ok := sig.Body[0].(string)
				if !ok || iface != "org.bluez.Device1" {
					continue
				}
				changes, ok := sig.Body[1].(map[string]dbus.Variant)
				if !ok || !hasActiveAdvertisementChange(changes) {
					continue
				}
				merged := knownProps[sig.Path]
				if merged == nil {
					merged = make(map[string]dbus.Variant)
					_ = conn.Object("org.bluez", sig.Path).Call("org.freedesktop.DBus.Properties.GetAll", 0, "org.bluez.Device1").Store(&merged)
				}
				for k, v := range changes {
					merged[k] = v
				}
				knownProps[sig.Path] = merged
				recordCandidate(pathMAC, merged)
			}
		}
	}
}

func selectSingleCandidate(found map[string]recoveryCandidate) (recoveryCandidate, error) {
	if len(found) == 0 {
		return recoveryCandidate{}, errors.New("no matching recovery device found")
	}
	if len(found) == 1 {
		for _, c := range found {
			return c, nil
		}
	}

	macs := make([]string, 0, len(found))
	for mac := range found {
		macs = append(macs, mac)
	}
	sort.Strings(macs)

	var sb strings.Builder
	sb.WriteString("multiple InfiniTime/PineTime recovery devices found; specify --mac to choose one:")
	for _, mac := range macs {
		c := found[mac]
		name := c.Name
		if name == "" {
			name = "<unnamed>"
		}
		fmt.Fprintf(&sb, "\n  - %s (%s, RSSI %d)", c.MAC, name, c.RSSI)
	}
	return recoveryCandidate{}, errors.New(sb.String())
}

func removeBlueZDevice(ctx context.Context, conn *dbus.Conn, adapterPath, devicePath dbus.ObjectPath) error {
	// Best-effort disconnect first in case BlueZ holds an active link.
	_ = conn.Object("org.bluez", devicePath).CallWithContext(ctx, "org.bluez.Device1.Disconnect", 0).Err

	err := conn.Object("org.bluez", adapterPath).CallWithContext(ctx, "org.bluez.Adapter1.RemoveDevice", 0, devicePath).Err
	if err != nil {
		var dbusErr dbus.Error
		if errors.As(err, &dbusErr) && dbusErr.Name == "org.bluez.Error.DoesNotExist" {
			return nil
		}
		return err
	}
	return nil
}

func waitForBlueZDevice(
	ctx context.Context,
	conn *dbus.Conn,
	adapterID string,
	adapterPath dbus.ObjectPath,
	devicePath dbus.ObjectPath,
	targetMAC string,
	timeout time.Duration,
) error {
	if err := conn.AddMatchSignal(
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchInterface("org.freedesktop.DBus.ObjectManager"),
		dbus.WithMatchMember("InterfacesAdded"),
	); err != nil {
		return err
	}
	defer conn.RemoveMatchSignal(
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchInterface("org.freedesktop.DBus.ObjectManager"),
		dbus.WithMatchMember("InterfacesAdded"),
	)

	if err := conn.AddMatchSignal(
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
	); err != nil {
		return err
	}
	defer conn.RemoveMatchSignal(
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
	)

	sigCh := make(chan *dbus.Signal, 64)
	conn.Signal(sigCh)
	defer conn.RemoveSignal(sigCh)

	stopDiscovery, err := startBlueZLEDiscovery(conn, adapterPath)
	if err != nil {
		return err
	}
	defer stopDiscovery()

	// Check if BlueZ already re-added the device immediately upon StartDiscovery.
	if _, err := conn.Object("org.bluez", devicePath).GetProperty("org.bluez.Device1.Address"); err == nil {
		return nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("device %s did not advertise within %s", targetMAC, timeout)
		case sig, ok := <-sigCh:
			if !ok || sig == nil {
				return errors.New("D-Bus signal channel closed while waiting for device")
			}
			switch sig.Name {
			case "org.freedesktop.DBus.ObjectManager.InterfacesAdded":
				if len(sig.Body) < 2 {
					continue
				}
				objPath, ok := sig.Body[0].(dbus.ObjectPath)
				if !ok || objPath != devicePath {
					continue
				}
				ifaces, ok := sig.Body[1].(map[string]map[string]dbus.Variant)
				if !ok {
					continue
				}
				if _, ok := ifaces["org.bluez.Device1"]; ok {
					return nil
				}
			case "org.freedesktop.DBus.Properties.PropertiesChanged":
				if sig.Path != devicePath || len(sig.Body) < 2 {
					continue
				}
				iface, ok := sig.Body[0].(string)
				if !ok || iface != "org.bluez.Device1" {
					continue
				}
				changes, ok := sig.Body[1].(map[string]dbus.Variant)
				if ok && hasActiveAdvertisementChange(changes) {
					return nil
				}
			}
		}
	}
}

func connectUnpairedAndResolve(
	ctx context.Context,
	conn *dbus.Conn,
	devicePath dbus.ObjectPath,
	connectTimeout time.Duration,
	resolveTimeout time.Duration,
) error {
	matchOpts := []dbus.MatchOption{
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchObjectPath(devicePath),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
	}
	if err := conn.AddMatchSignal(matchOpts...); err != nil {
		return err
	}
	defer conn.RemoveMatchSignal(matchOpts...)

	sigCh := make(chan *dbus.Signal, 32)
	conn.Signal(sigCh)
	defer conn.RemoveSignal(sigCh)

	devObj := conn.Object("org.bluez", devicePath)

	// Strictly call Device1.Connect() directly without Pair().
	connCtx, connCancel := context.WithTimeout(ctx, connectTimeout)
	err := devObj.CallWithContext(connCtx, "org.bluez.Device1.Connect", 0).Err
	connCancel()
	if err != nil {
		return fmt.Errorf("BLE Connect failed: %w", err)
	}

	// Check if ServicesResolved is already true.
	if prop, err := devObj.GetProperty("org.bluez.Device1.ServicesResolved"); err == nil {
		if resolved, ok := prop.Value().(bool); ok && resolved {
			return nil
		}
	}

	timer := time.NewTimer(resolveTimeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("timed out after %s waiting for BlueZ ServicesResolved", resolveTimeout)
		case sig, ok := <-sigCh:
			if !ok || sig == nil {
				return errors.New("D-Bus signal channel closed while waiting for ServicesResolved")
			}
			if sig.Path != devicePath || len(sig.Body) < 2 {
				continue
			}
			iface, ok := sig.Body[0].(string)
			if !ok || iface != "org.bluez.Device1" {
				continue
			}
			changes, ok := sig.Body[1].(map[string]dbus.Variant)
			if !ok {
				continue
			}
			if resVar, ok := changes["ServicesResolved"]; ok {
				if resolved, ok := resVar.Value().(bool); ok && resolved {
					return nil
				}
			}
			if connVar, ok := changes["Connected"]; ok {
				if connected, ok := connVar.Value().(bool); ok && !connected {
					return errors.New("device disconnected before GATT services were resolved")
				}
			}
		}
	}
}

type bluezDFUCharPaths struct {
	controlPoint dbus.ObjectPath
	packet       dbus.ObjectPath
	revision     dbus.ObjectPath
}

func discoverBlueZDFUChars(conn *dbus.Conn, devicePath dbus.ObjectPath) (bluezDFUCharPaths, error) {
	var objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object("org.bluez", dbus.ObjectPath("/")).Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objects); err != nil {
		return bluezDFUCharPaths{}, fmt.Errorf("query BlueZ GATT objects: %w", err)
	}

	return findDFUCharPaths(objects, devicePath)
}

func findDFUCharPaths(objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant, devicePath dbus.ObjectPath) (bluezDFUCharPaths, error) {
	var out bluezDFUCharPaths

	svcPrefix := string(devicePath) + "/service"
	var dfuSvcPath string
	for objPath, ifaces := range objects {
		pathStr := string(objPath)
		if !strings.HasPrefix(pathStr, svcPrefix) {
			continue
		}
		svcProps, ok := ifaces["org.bluez.GattService1"]
		if !ok {
			continue
		}
		uuidVar, ok := svcProps["UUID"]
		if !ok {
			continue
		}
		uuidStr, ok := uuidVar.Value().(string)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(uuidStr), dfuServiceUUIDStr) {
			dfuSvcPath = pathStr
			break
		}
	}

	if dfuSvcPath == "" {
		return out, fmt.Errorf("Legacy DFU service (%s) not found on device", dfuServiceUUIDStr)
	}

	charPrefix := dfuSvcPath + "/char"
	for objPath, ifaces := range objects {
		pathStr := string(objPath)
		if !strings.HasPrefix(pathStr, charPrefix) {
			continue
		}
		charProps, ok := ifaces["org.bluez.GattCharacteristic1"]
		if !ok {
			continue
		}
		uuidVar, ok := charProps["UUID"]
		if !ok {
			continue
		}
		uuidStr, ok := uuidVar.Value().(string)
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(uuidStr)) {
		case dfuControlPointUUIDStr:
			out.controlPoint = objPath
		case dfuPacketUUIDStr:
			out.packet = objPath
		case dfuRevisionUUIDStr:
			out.revision = objPath
		}
	}

	if out.controlPoint == "" {
		return out, fmt.Errorf("DFU Control Point characteristic (%s) not found", dfuControlPointUUIDStr)
	}
	if out.packet == "" {
		return out, fmt.Errorf("DFU Packet characteristic (%s) not found", dfuPacketUUIDStr)
	}

	return out, nil
}

type bluezDFUTransport struct {
	conn          *dbus.Conn
	devicePath    dbus.ObjectPath
	ctrlPointPath dbus.ObjectPath
	packetPath    dbus.ObjectPath
	revisionPath  dbus.ObjectPath
}

func (t *bluezDFUTransport) ReadRevision(ctx context.Context) (uint16, bool) {
	if t.revisionPath == "" {
		return 0, false
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var val []byte
	err := t.conn.Object("org.bluez", t.revisionPath).
		CallWithContext(readCtx, "org.bluez.GattCharacteristic1.ReadValue", 0, map[string]dbus.Variant{}).
		Store(&val)
	if err != nil || len(val) == 0 {
		return 0, false
	}
	if len(val) >= 2 {
		return binary.LittleEndian.Uint16(val[:2]), true
	}
	return uint16(val[0]), true
}

func (t *bluezDFUTransport) StartNotify(ctx context.Context) (<-chan []byte, <-chan struct{}, func(), error) {
	ctrlMatch := []dbus.MatchOption{
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchObjectPath(t.ctrlPointPath),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
	}
	devMatch := []dbus.MatchOption{
		dbus.WithMatchSender("org.bluez"),
		dbus.WithMatchObjectPath(t.devicePath),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
	}

	if err := t.conn.AddMatchSignal(ctrlMatch...); err != nil {
		return nil, nil, nil, err
	}
	if err := t.conn.AddMatchSignal(devMatch...); err != nil {
		_ = t.conn.RemoveMatchSignal(ctrlMatch...)
		return nil, nil, nil, err
	}

	sigCh := make(chan *dbus.Signal, 64)
	t.conn.Signal(sigCh)

	notifyCh := make(chan []byte, 64)
	disconnectCh := make(chan struct{})
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})

	go func() {
		defer close(doneCh)
		for {
			select {
			case <-stopCh:
				return
			case sig, ok := <-sigCh:
				if !ok || sig == nil {
					closeChanIfOpen(disconnectCh)
					return
				}
				if len(sig.Body) < 2 {
					continue
				}
				iface, ok := sig.Body[0].(string)
				if !ok {
					continue
				}
				changes, ok := sig.Body[1].(map[string]dbus.Variant)
				if !ok {
					continue
				}

				switch {
				case sig.Path == t.ctrlPointPath && iface == "org.bluez.GattCharacteristic1":
					if valVar, ok := changes["Value"]; ok {
						if raw, ok := valVar.Value().([]byte); ok {
							cp := make([]byte, len(raw))
							copy(cp, raw)
							select {
							case notifyCh <- cp:
							default:
							}
						}
					}
				case sig.Path == t.devicePath && iface == "org.bluez.Device1":
					if connVar, ok := changes["Connected"]; ok {
						if connected, ok := connVar.Value().(bool); ok && !connected {
							closeChanIfOpen(disconnectCh)
						}
					}
				}
			}
		}
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			_ = t.conn.Object("org.bluez", t.ctrlPointPath).Call("org.bluez.GattCharacteristic1.StopNotify", 0).Err
			close(stopCh)
			t.conn.RemoveSignal(sigCh)
			_ = t.conn.RemoveMatchSignal(ctrlMatch...)
			_ = t.conn.RemoveMatchSignal(devMatch...)
			<-doneCh
		})
	}

	startCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := t.conn.Object("org.bluez", t.ctrlPointPath).CallWithContext(startCtx, "org.bluez.GattCharacteristic1.StartNotify", 0).Err
	cancel()
	if err != nil {
		stop()
		return nil, nil, nil, err
	}

	return notifyCh, disconnectCh, stop, nil
}

func (t *bluezDFUTransport) WriteControl(ctx context.Context, data []byte) error {
	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return t.conn.Object("org.bluez", t.ctrlPointPath).CallWithContext(
		writeCtx,
		"org.bluez.GattCharacteristic1.WriteValue",
		0,
		data,
		map[string]dbus.Variant{"type": dbus.MakeVariant("request")},
	).Err
}

func (t *bluezDFUTransport) WritePacket(ctx context.Context, data []byte) error {
	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return t.conn.Object("org.bluez", t.packetPath).CallWithContext(
		writeCtx,
		"org.bluez.GattCharacteristic1.WriteValue",
		0,
		data,
		map[string]dbus.Variant{"type": dbus.MakeVariant("command")},
	).Err
}
