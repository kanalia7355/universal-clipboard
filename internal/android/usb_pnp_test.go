package android

import "testing"

func TestADBSerialFromDeviceTree(t *testing.T) {
	adb := []string{`USB\Class_ff&SubClass_42&Prot_01`, `USB\Class_ff&SubClass_42`, `USB\Class_ff`}
	fastboot := []string{`USB\Class_ff&SubClass_42&Prot_03`, `USB\Class_ff&SubClass_42`, `USB\Class_ff`}
	composite := []string{`USB\DevClass_00&SubClass_00&Prot_00`, `USB\COMPOSITE`}
	hub := []string{`USB\Class_09&SubClass_00&Prot_00`, `USB\Class_09`}
	for _, tc := range []struct {
		name          string
		iface, parent pnpNode
		serial        string
		ok            bool
	}{
		{"composite phone", pnpNode{`USB\VID_18D1&PID_4EE7&MI_01\7&1A2B3C&0&0001`, adb, false}, pnpNode{`USB\VID_18D1&PID_4EE7\0a1B2c3D`, composite, true}, "0a1B2c3D", true},
		{"composite phone without serial", pnpNode{`USB\VID_18D1&PID_4EE7&MI_01\7&1A2B3C&0&0001`, adb, false}, pnpNode{`USB\VID_18D1&PID_4EE7\5&2B1E&0&3`, composite, false}, "", true},
		{"single-interface phone behind a hub with a serial", pnpNode{`USB\VID_18D1&PID_4EE7\5&2B1E&0&3`, adb, false}, pnpNode{`USB\VID_05E3&PID_0610\HUB123`, hub, true}, "", true},
		{"phone in fastboot", pnpNode{`USB\VID_18D1&PID_4EE0\0a1B2c3D`, fastboot, true}, pnpNode{`USB\ROOT_HUB30\4&1&0&0`, hub, false}, "", false},
	} {
		if serial, ok := adbSerial(tc.iface, tc.parent); serial != tc.serial || ok != tc.ok {
			t.Errorf("%s: got %q, %v, want %q, %v", tc.name, serial, ok, tc.serial, tc.ok)
		}
	}
}
