// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package esxi

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vmware/govmomi/vim25/types"
)

// hostInfo holds the properties of the host.
type hostInfo struct {
	ref         types.ManagedObjectReference
	hw          types.HostHardwareSummary
	product     types.AboutInfo
	serial      string
	maintenance bool
	status      string
	health      *types.HealthSystemRuntime
	pnics       []types.PhysicalNic
	disks       []hostDisk
}

type hostDisk struct {
	name     string
	model    string
	capacity float64
}

// vmInfo holds the properties of one VM.
type vmInfo struct {
	ref        types.ManagedObjectReference
	name       string
	id         string // config.instanceUuid
	guestID    string
	numCPU     int32
	memoryMB   int32
	powerState types.VirtualMachinePowerState
	bootTime   *time.Time
	tools      string
	snapshots  int
	oldest     time.Time
	disks      []vmDisk
	nics       []int32 // Device keys of the NICs, sorted. NIC i is net<i>.
	template   bool    // config.template
}

type vmDisk struct {
	label    string // scsi0:0
	storage  string
	capacity float64
}

func (vm *vmInfo) running() bool {
	return vm.powerState == types.VirtualMachinePowerStatePoweredOn
}

// nicInstance returns the counter instance of the NIC with the device key
// in s: "<key>/net<N>", or "" if the VM has no such NIC. The instance has
// the interface label, so that the counter of a NIC that gets another label
// (when a NIC with a lower key is removed) starts again.
func (vm *vmInfo) nicInstance(s string) string {
	key, err := strconv.ParseInt(s, 10, 32)
	if err != nil {
		return ""
	}
	i, ok := slices.BinarySearch(vm.nics, int32(key))
	if !ok {
		return ""
	}
	return s + "/" + netName(i)
}

var netNames = func() []string {
	n := make([]string, 16)
	for i := range n {
		n[i] = "net" + strconv.Itoa(i)
	}
	return n
}()

func netName(i int) string {
	if i < len(netNames) {
		return netNames[i]
	}
	return "net" + strconv.Itoa(i)
}

type datastoreInfo struct {
	summary types.DatastoreSummary
}

// inventory holds the properties of one read.
type inventory struct {
	host       *hostInfo
	vms        []vmInfo
	datastores []datastoreInfo
	// autoStart is the config of the autostart manager. Nil: the read
	// does not have it (no manager, or the property is in the missing set).
	autoStart *types.HostAutoStartManagerConfig
}

// add decodes the objects of one RetrievePropertiesEx result. It keeps
// only the first HostSystem. A VM without config.instanceUuid is skipped.
// An object or a property in the missing set is not an error: the
// inventory does not have it.
func (inv *inventory) add(objects []types.ObjectContent) {
	for i := range objects {
		oc := &objects[i]
		switch oc.Obj.Type {
		case "HostSystem":
			if inv.host == nil {
				inv.host = decodeHost(oc)
			}
		case "VirtualMachine":
			inv.vms = append(inv.vms, vmInfo{})
			vm := &inv.vms[len(inv.vms)-1]
			decodeVM(oc, vm)
			if vm.id == "" {
				inv.vms = inv.vms[:len(inv.vms)-1]
			}
		case "Datastore":
			for _, p := range oc.PropSet {
				if s, ok := p.Val.(types.DatastoreSummary); ok && p.Name == "summary" {
					inv.datastores = append(inv.datastores, datastoreInfo{summary: s})
				}
			}
		case "HostAutoStartManager":
			for _, p := range oc.PropSet {
				if cfg, ok := p.Val.(types.HostAutoStartManagerConfig); ok && p.Name == "config" {
					inv.autoStart = &cfg
				}
			}
		}
	}
}

// sort puts the VMs in vm_id order and the datastores in name order.
func (inv *inventory) sort() {
	slices.SortFunc(inv.vms, func(a, b vmInfo) int { return strings.Compare(a.id, b.id) })
	slices.SortFunc(inv.datastores, func(a, b datastoreInfo) int {
		return strings.Compare(a.summary.Name, b.summary.Name)
	})
	if h := inv.host; h != nil {
		slices.SortFunc(h.pnics, func(a, b types.PhysicalNic) int { return strings.Compare(a.Device, b.Device) })
		slices.SortFunc(h.disks, func(a, b hostDisk) int { return strings.Compare(a.name, b.name) })
	}
}

func decodeHost(oc *types.ObjectContent) *hostInfo {
	h := &hostInfo{ref: oc.Obj}
	for _, p := range oc.PropSet {
		switch v := p.Val.(type) {
		case types.HostHardwareSummary:
			h.hw = v
		case types.AboutInfo:
			h.product = v
		case types.HostSystemInfo:
			h.serial = strings.TrimSpace(v.SerialNumber)
		case bool:
			if p.Name == "runtime.inMaintenanceMode" {
				h.maintenance = v
			}
		case types.ManagedEntityStatus:
			h.status = string(v)
		case types.HealthSystemRuntime:
			h.health = &v
		case types.ArrayOfPhysicalNic:
			h.pnics = v.PhysicalNic
		case types.ArrayOfScsiLun:
			for _, l := range v.ScsiLun {
				// Only disks, not the CD-ROM and other LUNs.
				d, ok := l.(*types.HostScsiDisk)
				if !ok || d.CanonicalName == "" {
					continue
				}
				h.disks = append(h.disks, hostDisk{
					name:     d.CanonicalName,
					model:    strings.TrimSpace(d.Model),
					capacity: float64(d.Capacity.Block) * float64(d.Capacity.BlockSize),
				})
			}
		}
	}
	return h
}

func decodeVM(oc *types.ObjectContent, vm *vmInfo) {
	vm.ref = oc.Obj
	for _, p := range oc.PropSet {
		switch p.Name {
		case "name":
			vm.name, _ = p.Val.(string)
		case "config.instanceUuid":
			vm.id, _ = p.Val.(string)
		case "config.guestId":
			vm.guestID, _ = p.Val.(string)
		case "config.hardware.numCPU":
			vm.numCPU, _ = p.Val.(int32)
		case "config.hardware.memoryMB":
			vm.memoryMB, _ = p.Val.(int32)
		case "runtime.powerState":
			vm.powerState, _ = p.Val.(types.VirtualMachinePowerState)
		case "runtime.bootTime":
			if t, ok := p.Val.(time.Time); ok {
				vm.bootTime = &t
			}
		case "guest.toolsRunningStatus":
			vm.tools, _ = p.Val.(string)
		case "config.template":
			vm.template, _ = p.Val.(bool)
		case "snapshot":
			if s, ok := p.Val.(types.VirtualMachineSnapshotInfo); ok {
				countSnapshots(s.RootSnapshotList, vm)
			}
		case "config.hardware.device":
			if a, ok := p.Val.(types.ArrayOfVirtualDevice); ok {
				decodeDevices(a.VirtualDevice, vm)
			}
		}
	}
}

func countSnapshots(list []types.VirtualMachineSnapshotTree, vm *vmInfo) {
	for i := range list {
		s := &list[i]
		vm.snapshots++
		if vm.oldest.IsZero() || s.CreateTime.Before(vm.oldest) {
			vm.oldest = s.CreateTime
		}
		countSnapshots(s.ChildSnapshotList, vm)
	}
}

type controller struct {
	key  int32
	bus  string
	busN int32
}

func decodeDevices(devices []types.BaseVirtualDevice, vm *vmInfo) {
	var ctrls [8]controller
	cs := ctrls[:0]
	for _, d := range devices {
		var bus string
		switch d.(type) {
		case types.BaseVirtualSCSIController:
			bus = "scsi"
		case types.BaseVirtualSATAController:
			bus = "sata"
		case *types.VirtualIDEController:
			bus = "ide"
		case *types.VirtualNVMEController:
			bus = "nvme"
		default:
			if nic, ok := d.(types.BaseVirtualEthernetCard); ok {
				vm.nics = append(vm.nics, nic.GetVirtualEthernetCard().Key)
			}
			continue
		}
		vc := d.(types.BaseVirtualController).GetVirtualController()
		cs = append(cs, controller{key: vc.Key, bus: bus, busN: vc.BusNumber})
	}
	slices.Sort(vm.nics)

	for _, d := range devices {
		disk, ok := d.(*types.VirtualDisk)
		if !ok || disk.UnitNumber == nil {
			continue
		}
		var label string
		for _, c := range cs {
			if c.key == disk.ControllerKey {
				label = c.bus + strconv.Itoa(int(c.busN)) + ":" + strconv.Itoa(int(*disk.UnitNumber))
				break
			}
		}
		if label == "" {
			continue
		}
		capacity := disk.CapacityInBytes
		if capacity <= 0 {
			capacity = disk.CapacityInKB * 1024
		}
		var storage string
		if b, ok := disk.Backing.(types.BaseVirtualDeviceFileBackingInfo); ok {
			storage = datastoreName(b.GetVirtualDeviceFileBackingInfo().FileName)
		}
		vm.disks = append(vm.disks, vmDisk{label: label, storage: storage, capacity: float64(capacity)})
	}
	slices.SortFunc(vm.disks, func(a, b vmDisk) int { return strings.Compare(a.label, b.label) })
}

// datastoreName returns the datastore name in "[name] path", or "".
func datastoreName(file string) string {
	if !strings.HasPrefix(file, "[") {
		return ""
	}
	end := strings.IndexByte(file, ']')
	if end < 0 {
		return ""
	}
	return file[1:end]
}
