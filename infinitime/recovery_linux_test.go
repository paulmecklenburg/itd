//go:build linux

package infinitime

import (
	"strings"
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestIsRecoveryCandidateProps(t *testing.T) {
	tests := []struct {
		name  string
		props map[string]dbus.Variant
		want  bool
	}{
		{
			name:  "empty",
			props: nil,
			want:  false,
		},
		{
			name: "InfiniTime name",
			props: map[string]dbus.Variant{
				"Name": dbus.MakeVariant("InfiniTime"),
			},
			want: true,
		},
		{
			name: "PineTime old recovery name",
			props: map[string]dbus.Variant{
				"Name": dbus.MakeVariant("PineTime"),
			},
			want: true,
		},
		{
			name: "Legacy DFU UUID only",
			props: map[string]dbus.Variant{
				"Name":  dbus.MakeVariant("CustomWatch"),
				"UUIDs": dbus.MakeVariant([]string{"00001530-1212-EFDE-1523-785FEABCD123"}),
			},
			want: true,
		},
		{
			name: "unrelated BLE device",
			props: map[string]dbus.Variant{
				"Name":  dbus.MakeVariant("Headphones"),
				"UUIDs": dbus.MakeVariant([]string{"0000180f-0000-1000-8000-00805f9b34fb"}),
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRecoveryCandidateProps(tc.props); got != tc.want {
				t.Fatalf("isRecoveryCandidateProps() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSelectSingleCandidate(t *testing.T) {
	if _, err := selectSingleCandidate(nil); err == nil {
		t.Fatal("expected error for empty candidate map")
	}

	single, err := selectSingleCandidate(map[string]recoveryCandidate{
		"AA:BB:CC:DD:EE:FF": {MAC: "AA:BB:CC:DD:EE:FF", Name: "InfiniTime", RSSI: -55},
	})
	if err != nil {
		t.Fatalf("selectSingleCandidate single failed: %v", err)
	}
	if single.MAC != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("got MAC %q, want AA:BB:CC:DD:EE:FF", single.MAC)
	}

	_, err = selectSingleCandidate(map[string]recoveryCandidate{
		"AA:BB:CC:DD:EE:FF": {MAC: "AA:BB:CC:DD:EE:FF", Name: "InfiniTime", RSSI: -55},
		"11:22:33:44:55:66": {MAC: "11:22:33:44:55:66", Name: "PineTime", RSSI: -62},
	})
	if err == nil {
		t.Fatal("expected error when multiple recovery devices match")
	}
	if !strings.Contains(err.Error(), "11:22:33:44:55:66") || !strings.Contains(err.Error(), "AA:BB:CC:DD:EE:FF") || !strings.Contains(err.Error(), "--mac") {
		t.Fatalf("unexpected multi-device error: %v", err)
	}
}

func TestFindDFUCharPaths(t *testing.T) {
	devPath := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF")
	dfuSvc := dbus.ObjectPath(string(devPath) + "/service0010")
	otherSvc := dbus.ObjectPath(string(devPath) + "/service0020")

	objects := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		otherSvc: {
			"org.bluez.GattService1": {
				"UUID": dbus.MakeVariant("00001805-0000-1000-8000-00805f9b34fb"),
			},
		},
		dfuSvc: {
			"org.bluez.GattService1": {
				"UUID": dbus.MakeVariant(dfuServiceUUIDStr),
			},
		},
		dbus.ObjectPath(string(dfuSvc) + "/char0011"): {
			"org.bluez.GattCharacteristic1": {
				"UUID": dbus.MakeVariant(dfuControlPointUUIDStr),
			},
		},
		dbus.ObjectPath(string(dfuSvc) + "/char0013"): {
			"org.bluez.GattCharacteristic1": {
				"UUID": dbus.MakeVariant(dfuPacketUUIDStr),
			},
		},
		dbus.ObjectPath(string(dfuSvc) + "/char0015"): {
			"org.bluez.GattCharacteristic1": {
				"UUID": dbus.MakeVariant(dfuRevisionUUIDStr),
			},
		},
	}

	got, err := findDFUCharPaths(objects, devPath)
	if err != nil {
		t.Fatalf("findDFUCharPaths failed: %v", err)
	}
	if got.controlPoint != dbus.ObjectPath(string(dfuSvc)+"/char0011") {
		t.Fatalf("controlPoint = %q", got.controlPoint)
	}
	if got.packet != dbus.ObjectPath(string(dfuSvc)+"/char0013") {
		t.Fatalf("packet = %q", got.packet)
	}
	if got.revision != dbus.ObjectPath(string(dfuSvc)+"/char0015") {
		t.Fatalf("revision = %q", got.revision)
	}

	// Optional revision characteristic omitted should still succeed.
	delete(objects, dbus.ObjectPath(string(dfuSvc)+"/char0015"))
	got, err = findDFUCharPaths(objects, devPath)
	if err != nil {
		t.Fatalf("findDFUCharPaths without revision failed: %v", err)
	}
	if got.revision != "" {
		t.Fatalf("expected empty revision path, got %q", got.revision)
	}

	// Missing packet characteristic must fail.
	delete(objects, dbus.ObjectPath(string(dfuSvc)+"/char0013"))
	if _, err := findDFUCharPaths(objects, devPath); err == nil {
		t.Fatal("expected error when packet characteristic is missing")
	}
}
