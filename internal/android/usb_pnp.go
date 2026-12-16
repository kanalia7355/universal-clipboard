package android

import (
	"slices"
	"strings"
)

type pnpNode struct {
	instanceID    string
	compatibleIDs []string
	uniqueID      bool
}

func (n pnpNode) compatible(id string) bool {
	return slices.ContainsFunc(n.compatibleIDs, func(c string) bool { return strings.EqualFold(c, id) })
}

func adbSerial(iface, parent pnpNode) (serial string, ok bool) {
	if !iface.compatible(`USB\Class_ff&SubClass_42&Prot_01`) {
		return "", false
	}
	usb := iface
	if parent.compatible(`USB\COMPOSITE`) {
		usb = parent
	}
	if !usb.uniqueID {
		return "", true
	}
	return usb.instanceID[strings.LastIndex(usb.instanceID, `\`)+1:], true
}
