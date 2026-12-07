//go:build !linux

package sites

func constrainHostCapacity(cpu, memory int64) (int64, int64, error) {
	return cpu, memory, nil
}
