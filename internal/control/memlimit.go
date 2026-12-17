package control

// ContainerMemoryLimit is the memory limit this process runs under, in
// bytes: the tightest memory.max of its cgroup and that cgroup's parents.
// It is 0 when there is none or it cannot be read.
func ContainerMemoryLimit() int64 { return memoryLimit() }
