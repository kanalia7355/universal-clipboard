package android

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const errTimeout = windows.ERROR_SEM_TIMEOUT

var errRefused error = windows.WSAECONNREFUSED

var (
	winusb   = windows.NewLazySystemDLL("winusb.dll")
	cfgmgr32 = windows.NewLazySystemDLL("cfgmgr32.dll")

	procInitialize             = winusb.NewProc("WinUsb_Initialize")
	procFree                   = winusb.NewProc("WinUsb_Free")
	procQueryInterfaceSettings = winusb.NewProc("WinUsb_QueryInterfaceSettings")
	procQueryPipe              = winusb.NewProc("WinUsb_QueryPipe")
	procSetPipePolicy          = winusb.NewProc("WinUsb_SetPipePolicy")
	procReadPipe               = winusb.NewProc("WinUsb_ReadPipe")
	procWritePipe              = winusb.NewProc("WinUsb_WritePipe")
	procAbortPipe              = winusb.NewProc("WinUsb_AbortPipe")

	procGetInterfaceProperty = cfgmgr32.NewProc("CM_Get_Device_Interface_PropertyW")
	procLocateDevNode        = cfgmgr32.NewProc("CM_Locate_DevNodeW")
	procGetParent            = cfgmgr32.NewProc("CM_Get_Parent")
	procGetDeviceID          = cfgmgr32.NewProc("CM_Get_Device_IDW")
	procGetRegistryProperty  = cfgmgr32.NewProc("CM_Get_DevNode_Registry_PropertyW")
)

var adbInterfaceClass = windows.GUID{Data1: 0xf72fe0d4, Data2: 0xcbcb, Data3: 0x407d, Data4: [8]byte{0x88, 0x14, 0x9e, 0xd6, 0x73, 0xd0, 0xdd, 0x6b}}

var devpkeyInstanceID = windows.DEVPROPKEY{
	FmtID: windows.DEVPROPGUID{Data1: 0x78c34fc8, Data2: 0x104a, Data3: 0x4aca, Data4: [8]byte{0x9e, 0xa4, 0x52, 0x4d, 0x52, 0x99, 0x6e, 0x57}},
	PID:   256,
}

const (
	cmDRPCompatibleIDs = 0x03
	cmDRPCapabilities  = 0x10
	cmDevCapUniqueID   = 0x10
)

type usbInterface struct {
	path       string
	in, out    uint32
	packetSize int
}

func usbDevices(string) []device {
	paths, err := windows.CM_Get_Device_Interface_List("", &adbInterfaceClass, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
	if err != nil {
		return nil
	}
	var list []device
	for _, path := range paths {
		iface, parent, err := interfaceNodes(path)
		if err != nil {
			continue
		}
		if serial, ok := adbSerial(iface, parent); ok {
			list = append(list, device{transport: serial, state: "device", usb: &usbInterface{path: path}})
		}
	}
	return list
}

func interfaceNodes(path string) (iface, parent pnpNode, err error) {
	id, err := interfaceInstanceID(path)
	if err != nil {
		return pnpNode{}, pnpNode{}, err
	}
	name, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return pnpNode{}, pnpNode{}, err
	}
	var node windows.DEVINST
	if err := cmCall(procLocateDevNode, uintptr(unsafe.Pointer(&node)), uintptr(unsafe.Pointer(name)), 0); err != nil {
		return pnpNode{}, pnpNode{}, err
	}
	iface = describeNode(node)
	var up windows.DEVINST
	if cmCall(procGetParent, uintptr(unsafe.Pointer(&up)), uintptr(node), 0) == nil {
		parent = describeNode(up)
	}
	return iface, parent, nil
}

func interfaceInstanceID(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, windows.MAX_DEVICE_ID_LEN+1)
	size := uint32(len(buf) * 2)
	var kind windows.DEVPROPTYPE
	if err := cmCall(procGetInterfaceProperty, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&devpkeyInstanceID)),
		uintptr(unsafe.Pointer(&kind)), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0); err != nil {
		return "", err
	}
	if kind != windows.DEVPROP_TYPE_STRING {
		return "", errors.New("device interface has no instance ID")
	}
	return windows.UTF16ToString(buf), nil
}

func describeNode(node windows.DEVINST) pnpNode {
	var n pnpNode
	id := make([]uint16, windows.MAX_DEVICE_ID_LEN+1)
	if cmCall(procGetDeviceID, uintptr(node), uintptr(unsafe.Pointer(&id[0])), uintptr(len(id)), 0) == nil {
		n.instanceID = windows.UTF16ToString(id)
	}
	if ids, err := registryProperty(node, cmDRPCompatibleIDs); err == nil {
		n.compatibleIDs = strings.FieldsFunc(string(utf16.Decode(ids)), func(r rune) bool { return r == 0 })
	}
	if caps, err := registryProperty(node, cmDRPCapabilities); err == nil && len(caps) >= 2 {
		n.uniqueID = (uint32(caps[0])|uint32(caps[1])<<16)&cmDevCapUniqueID != 0
	}
	return n
}

func registryProperty(node windows.DEVINST, property uint32) ([]uint16, error) {
	var size uint32
	err := cmCall(procGetRegistryProperty, uintptr(node), uintptr(property), 0, 0, uintptr(unsafe.Pointer(&size)), 0)
	if !errors.Is(err, windows.CR_BUFFER_SMALL) {
		return nil, fmt.Errorf("device property %d: %w", property, err)
	}
	buf := make([]uint16, size/2+1)
	if err := cmCall(procGetRegistryProperty, uintptr(node), uintptr(property), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0); err != nil {
		return nil, err
	}
	return buf[:size/2], nil
}

//go:uintptrescapes
func cmCall(proc *windows.LazyProc, args ...uintptr) error {
	if err := proc.Find(); err != nil {
		return err
	}
	if r, _, _ := proc.Call(args...); windows.CONFIGRET(r) != windows.CR_SUCCESS {
		return windows.CONFIGRET(r)
	}
	return nil
}

type usbConn struct {
	*usbInterface
	file   windows.Handle
	handle uintptr
	bulk   func(uint32, []byte, uint32) (int, error)
	done   chan struct{}
	once   sync.Once
	mu     sync.RWMutex
}

type usbInterfaceDescriptor struct {
	length, descriptorType, number, alternate, endpoints uint8
	class, subClass, protocol, name                      uint8
}

type pipeInformation struct {
	pipeType   int32
	id         uint8
	packetSize uint16
	interval   uint8
}

const (
	pipeBulk            = 2
	pipeTransferTimeout = 3
)

func (u *usbInterface) open() (*usbConn, error) {
	if err := winusb.Load(); err != nil {
		return nil, fmt.Errorf("Windows has no WinUSB support for Android USB: %w", err)
	}
	path, err := windows.UTF16PtrFromString(u.path)
	if err != nil {
		return nil, err
	}
	f, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OVERLAPPED, 0)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return nil, errors.New("Android USB interface already in use. Stop UClip and adb before pairing again or use --reuse")
	}
	if err != nil {
		return nil, err
	}
	var h uintptr
	if r, _, err := procInitialize.Call(uintptr(f), uintptr(unsafe.Pointer(&h))); r == 0 {
		windows.CloseHandle(f)
		return nil, fmt.Errorf("open the Android USB interface with WinUSB. Install the Google USB Driver or your phone maker's driver: %w", err)
	}
	c := &usbConn{usbInterface: &usbInterface{path: u.path}, file: f, handle: h, done: make(chan struct{})}
	c.bulk = c.pipe
	var desc usbInterfaceDescriptor
	if r, _, err := procQueryInterfaceSettings.Call(h, 0, uintptr(unsafe.Pointer(&desc))); r == 0 {
		c.Close()
		return nil, err
	}
	if desc.class != 0xff || desc.subClass != 0x42 || desc.protocol != 0x01 {
		c.Close()
		return nil, errors.New("not an Android debugging interface")
	}
	for i := range desc.endpoints {
		var pipe pipeInformation
		if r, _, _ := procQueryPipe.Call(h, 0, uintptr(i), uintptr(unsafe.Pointer(&pipe))); r == 0 || pipe.pipeType != pipeBulk {
			continue
		}
		if pipe.id&128 != 0 {
			c.in = uint32(pipe.id)
		} else {
			c.out, c.packetSize = uint32(pipe.id), int(pipe.packetSize)
		}
	}
	if c.in == 0 || c.out == 0 || c.packetSize == 0 {
		c.Close()
		return nil, errors.New("Android debugging interface has no bulk endpoints")
	}
	if err := c.drain(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *usbConn) pipe(endpoint uint32, data []byte, timeout uint32) (int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	select {
	case <-c.done:
		return 0, io.ErrClosedPipe
	default:
	}
	if r, _, err := procSetPipePolicy.Call(c.handle, uintptr(endpoint), pipeTransferTimeout, 4, uintptr(unsafe.Pointer(&timeout))); r == 0 {
		return 0, err
	}
	var buf *byte
	if len(data) > 0 {
		buf = &data[0]
	}
	proc := procWritePipe
	if endpoint&128 != 0 {
		proc = procReadPipe
	}
	var n uint32
	if r, _, err := proc.Call(c.handle, uintptr(endpoint), uintptr(unsafe.Pointer(buf)), uintptr(len(data)), uintptr(unsafe.Pointer(&n)), 0); r == 0 {
		return int(n), err
	}
	return int(n), nil
}

func (c *usbConn) Close() error {
	c.once.Do(func() {
		close(c.done)
		for !c.mu.TryLock() {
			procAbortPipe.Call(c.handle, uintptr(c.in))
			procAbortPipe.Call(c.handle, uintptr(c.out))
			time.Sleep(10 * time.Millisecond)
		}
		procFree.Call(c.handle)
		windows.CloseHandle(c.file)
		c.mu.Unlock()
	})
	return nil
}
