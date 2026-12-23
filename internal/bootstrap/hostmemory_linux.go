package bootstrap

import "os"

func readHostMemory() (hostMemory, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return hostMemory{}, err
	}
	return parseMeminfo(string(data))
}
