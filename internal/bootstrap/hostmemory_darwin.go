package bootstrap

import (
	"encoding/binary"
	"errors"

	"golang.org/x/sys/unix"
)

// readHostMemory reads the kernel's own account. macOS grows its swap as it
// needs, so the total says little, and it judges its own pressure.
func readHostMemory() (m hostMemory, err error) {
	if m.total, err = unix.SysctlUint64("hw.memsize"); err != nil {
		return m, err
	}
	// struct xsw_usage: total, available and used, eight bytes each.
	swap, err := unix.SysctlRaw("vm.swapusage")
	if err != nil {
		return m, err
	}
	if len(swap) < 24 {
		return m, errors.New("vm.swapusage is too short")
	}
	m.swapTotal, m.swapUsed = binary.LittleEndian.Uint64(swap), binary.LittleEndian.Uint64(swap[16:])
	// 1 is normal, 2 a warning and 4 critical.
	if level, e := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); e == nil {
		m.pressed = level > 1
	}
	return m, nil
}
