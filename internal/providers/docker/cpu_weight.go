package docker

import "strconv"

// validCPUWeight rejects values that would put a job above the default weight
// of the agent and host services.
func validCPUWeight(weight int) bool { return weight >= 1 && weight <= 100 }

// cpuSharesArgs maps a cgroup v2 weight to Docker's --cpu-shares, whose
// default is 1024. Docker applies shares on cgroup v1 and converts them to
// cpu.weight on v2; the conversion depends on the OCI runtime version, but
// 1024 or less never exceeds the default weight. In an aggregate group the
// weight belongs on the group, not on the containers that share it.
func cpuSharesArgs(weight int) []string {
	if !validCPUWeight(weight) {
		return nil
	}
	return []string{"--cpu-shares", strconv.Itoa(max(2, weight*1024/100))}
}
