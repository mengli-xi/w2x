package process

import "strconv"

// observeLinux 用 boot_id 加 /proc/<pid>/stat starttime 生成 tick 级 birth marker。
//
// boot_id 防止重启后相同 PID/ticks 组合被误认成旧进程；stat 不存在时才可能是 missing，boot_id 读取
// 失败只能是 unknown。
func (o *observer) observeLinux(pid int) Observation {
	bootData, err := o.readFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return Unknown(ioReason(err))
	}
	statData, err := o.readFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		if isNotExist(err) {
			return Missing()
		}
		return Unknown(ioReason(err))
	}
	bootID, okBoot := parseExactUUIDOutput(bootData)
	startTicks, okTicks := parseLinuxProcStatStartTicks(statData)
	if !okBoot || !okTicks {
		return Unknown(ReasonMalformedPlatformData)
	}
	return Live("linux-proc-v1:"+bootID+":"+startTicks, PrecisionTick)
}
