package android

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

var (
	diskInterfaceClass     = windows.GUID{Data1: 0x53f56307, Data2: 0xb6bf, Data3: 0x11d0, Data4: [8]byte{0x94, 0xf2, 0x00, 0xa0, 0xc9, 0x1e, 0xfb, 0x8b}}
	volumeInterfaceClass   = windows.GUID{Data1: 0x53f5630d, Data2: 0xb6bf, Data3: 0x11d0, Data4: [8]byte{0x94, 0xf2, 0x00, 0xa0, 0xc9, 0x1e, 0xfb, 0x8b}}
	networkInterfaceClass  = windows.GUID{Data1: 0xcac88484, Data2: 0x7515, Data3: 0x4c03, Data4: [8]byte{0x82, 0xe6, 0x71, 0xa8, 0x7a, 0xba, 0xc3, 0x61}}
	hidInterfaceClass      = windows.GUID{Data1: 0x4d1e55b2, Data2: 0xf16f, Data3: 0x11cf, Data4: [8]byte{0x88, 0xcb, 0x00, 0x11, 0x11, 0x00, 0x00, 0x30}}
	monitorInterfaceClass  = windows.GUID{Data1: 0xe6f07b5f, Data2: 0xee97, Data3: 0x4a90, Data4: [8]byte{0xb0, 0x76, 0x33, 0xf5, 0x7b, 0xf4, 0xea, 0xa7}}
	commonInterfaceClasses = []windows.GUID{diskInterfaceClass, volumeInterfaceClass, networkInterfaceClass, hidInterfaceClass, monitorInterfaceClass}
	devpkeyParent          = windows.DEVPROPKEY{
		FmtID: windows.DEVPROPGUID{Data1: 0x4340a6c5, Data2: 0x93fa, Data3: 0x4706, Data4: [8]byte{0x97, 0x2c, 0x7b, 0x64, 0x80, 0x08, 0xa5, 0xa7}},
		PID:   8,
	}
)

const setupAPIUniqueIDCapability = 0x10

type setupAPIDevice struct {
	node     pnpNode
	parentID string
}

func TestInterfaceNodesMatchSetupAPI(t *testing.T) {
	devices := presentDevicesFromSetupAPI(t)
	var checked, parents int
	var compatibleIDsCompared bool
	for _, want := range devices {
		for _, class := range commonInterfaceClasses {
			paths, err := windows.CM_Get_Device_Interface_List(want.node.instanceID, &class, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
			if err != nil {
				continue
			}
			for _, path := range paths {
				checked++
				iface, parent, err := interfaceNodes(path)
				if err != nil {
					t.Errorf("interface %d: %v", checked, err)
					continue
				}
				compatibleIDsCompared = compatibleIDsCompared || len(want.node.compatibleIDs) > 0
				comparePNPNode(t, checked, "device", iface, want.node)
				if wantParent, ok := devices[strings.ToUpper(want.parentID)]; ok {
					parents++
					compatibleIDsCompared = compatibleIDsCompared || len(wantParent.node.compatibleIDs) > 0
					comparePNPNode(t, checked, "parent", parent, wantParent.node)
				} else if want.parentID != "" && !strings.EqualFold(parent.instanceID, want.parentID) {
					t.Errorf("interface %d: parent instance ID differs from SetupAPI", checked)
				}
			}
		}
	}
	t.Logf("checked %d interfaces and compared %d parent nodes", checked, parents)
	if checked == 0 {
		t.Skip("no present device interface of a common class")
	}
	if !compatibleIDsCompared {
		t.Skip("no present device with a common interface class or its parent has compatible IDs")
	}
}

func presentDevicesFromSetupAPI(t *testing.T) map[string]setupAPIDevice {
	set, err := windows.SetupDiGetClassDevsEx(nil, "", 0, windows.DIGCF_ALLCLASSES|windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close()
	devices := map[string]setupAPIDevice{}
	for i := 0; ; i++ {
		data, err := set.EnumDeviceInfo(i)
		if err == windows.ERROR_NO_MORE_ITEMS {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		id, err := set.DeviceInstanceID(data)
		if err != nil {
			t.Fatal(err)
		}
		device := setupAPIDevice{node: pnpNode{instanceID: id}}
		if ids, err := set.DeviceRegistryProperty(data, windows.SPDRP_COMPATIBLEIDS); err == nil {
			device.node.compatibleIDs, _ = ids.([]string)
		}
		if caps, err := set.DeviceRegistryProperty(data, windows.SPDRP_CAPABILITIES); err == nil {
			flags, _ := caps.(uint32)
			device.node.uniqueID = flags&setupAPIUniqueIDCapability != 0
		}
		if parent, err := windows.SetupDiGetDeviceProperty(set, data, &devpkeyParent); err == nil {
			device.parentID, _ = parent.(string)
		}
		devices[strings.ToUpper(id)] = device
	}
	return devices
}

func comparePNPNode(t *testing.T, index int, role string, got, want pnpNode) {
	t.Helper()
	if !strings.EqualFold(got.instanceID, want.instanceID) {
		t.Errorf("interface %d: %s instance ID differs from SetupAPI", index, role)
	}
	if !slices.Equal(got.compatibleIDs, want.compatibleIDs) {
		t.Errorf("interface %d: %s compatible IDs differ from SetupAPI", index, role)
	}
	if got.uniqueID != want.uniqueID {
		t.Errorf("interface %d: %s unique ID capability differs from SetupAPI", index, role)
	}
}
