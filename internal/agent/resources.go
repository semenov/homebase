package agent

import (
	"bufio"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

var (
	sizeRe   = regexp.MustCompile(`^([\d.]+)\s*([kKMGTP]?i?B)$`)
	memoryRe = regexp.MustCompile(`(?i)^\d+[bkmg]?$`)
)

// overridable in tests
var (
	procRoot   = "/proc"
	cgroupRoot = "/sys/fs/cgroup"
)

// parseSize converts docker's human sizes ("30.04MiB", "25.1kB") to bytes.
func parseSize(s string) int64 {
	m := sizeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	mult := map[string]float64{
		"B": 1, "kB": 1e3, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
		"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40,
	}[m[2]]
	return int64(n * mult)
}

// validMemory tells whether docker accepts s as a memory limit.
func validMemory(s string) bool { return memoryRe.MatchString(s) && memoryBytes(s) >= 6<<20 }

// memoryBytes converts a docker memory limit ("256m") to bytes.
func memoryBytes(s string) int64 {
	if s == "" {
		return 0
	}
	s = strings.ToLower(s)
	mult := int64(1)
	switch s[len(s)-1] {
	case 'k':
		mult = 1 << 10
	case 'm':
		mult = 1 << 20
	case 'g':
		mult = 1 << 30
	}
	n, _ := strconv.ParseInt(strings.TrimRight(s, "bkmg"), 10, 64)
	return n * mult
}

type containerStats struct {
	cpu float64
	mem int64
}

// overridable in tests
var cpuSample = 500 * time.Millisecond

// statsFor samples CPU and memory of the given containers. They come from the
// containers' cgroups: memory without file cache, which docker doesn't tell, and
// CPU because `docker stats` takes two seconds. It is the fallback for what
// can't be read there (CPU with cgroup v1).
func statsFor(containers []string) map[string]containerStats {
	out := map[string]containerStats{}
	if len(containers) == 0 {
		return out
	}
	pids := containerPIDs(containers)
	before, start := map[string]int64{}, time.Now()
	for name, pid := range pids {
		if used, ok := cgroupCPU(pid); ok {
			before[name] = used
		}
	}
	var rest []string
	for _, name := range containers {
		if _, ok := before[name]; !ok {
			rest = append(rest, name)
		}
	}
	if len(rest) > 0 {
		out = dockerStats(rest)
	}
	if len(before) > 0 {
		time.Sleep(cpuSample - time.Since(start))
	}
	for name, was := range before {
		if used, ok := cgroupCPU(pids[name]); ok {
			percent := float64(used-was) / float64(time.Since(start).Microseconds()) * 100
			out[name] = containerStats{cpu: math.Round(percent*100) / 100}
		}
	}
	for name, pid := range pids {
		if mem, ok := cgroupMemory(pid); ok {
			cs := out[name]
			cs.mem = mem
			out[name] = cs
		}
	}
	return out
}

func dockerStats(containers []string) map[string]containerStats {
	out := map[string]containerStats{}
	args := append([]string{"stats", "--no-stream", "--format", "{{json .}}"}, containers...)
	raw, _ := output("docker", args...)
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		var s struct{ Name, CPUPerc, MemUsage string }
		if json.Unmarshal(sc.Bytes(), &s) != nil {
			continue
		}
		cpu, _ := strconv.ParseFloat(strings.TrimSuffix(s.CPUPerc, "%"), 64)
		used, _, _ := strings.Cut(s.MemUsage, "/")
		out[s.Name] = containerStats{cpu: cpu, mem: parseSize(used)}
	}
	return out
}

// containerPIDs maps container names to their processes' host PIDs.
func containerPIDs(containers []string) map[string]int {
	out := map[string]int{}
	args := append([]string{"inspect", "--format", "{{.Name}} {{.State.Pid}}"}, containers...)
	raw, _ := output("docker", args...) // it fails if one is gone, but prints the others
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, err := strconv.Atoi(f[1])
		if err != nil || pid <= 0 {
			continue
		}
		out[strings.TrimPrefix(f[0], "/")] = pid
	}
	return out
}

// cgroupMemory returns the memory a cgroup's processes hold without file
// cache, keeping shared memory (tmpfs/shmem), anonymous and kernel memory;
// it is close to process RSS. On v2 memory.stat's file includes shmem, so the
// result is usage - file + shmem; on v1 it is usage - cache + shmem.
func cgroupMemory(pid int) (int64, bool) {
	ver, dir, ok := cgroupDir(pid)
	if !ok {
		return 0, false
	}
	usageFile := "memory.current"
	if ver == 1 {
		usageFile = "memory.usage_in_bytes"
	}
	ub, err := os.ReadFile(filepath.Join(dir, usageFile))
	if err != nil {
		return 0, false
	}
	usage, err := strconv.ParseInt(strings.TrimSpace(string(ub)), 10, 64)
	if err != nil || usage < 0 {
		return 0, false
	}
	sb, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
	if err != nil {
		return 0, false
	}
	stat := parseStat(string(sb))
	var file, shmem int64
	if ver == 1 {
		if file, ok = stat["total_cache"]; !ok {
			file, ok = stat["cache"]
		}
		if !ok {
			return 0, false
		}
		if shmem, ok = stat["total_shmem"]; !ok {
			shmem = stat["shmem"]
		}
	} else {
		if file, ok = stat["file"]; !ok {
			return 0, false
		}
		shmem = stat["shmem"]
	}
	held := usage - file + shmem
	if held < 0 {
		held = 0
	}
	return held, true
}

// cgroupCPU returns the processor time a process's cgroup has used, in
// microseconds. Only with cgroup v2.
func cgroupCPU(pid int) (int64, bool) {
	ver, dir, ok := cgroupDir(pid)
	if !ok || ver != 2 {
		return 0, false
	}
	b, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return 0, false
	}
	used, ok := parseStat(string(b))["usage_usec"]
	return used, ok
}

// cgroupDir finds the folder of a process's (memory) cgroup.
func cgroupDir(pid int) (version int, dir string, ok bool) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return 0, "", false
	}
	version, rel, ok := parseProcCgroup(string(b))
	if !ok {
		return 0, "", false
	}
	root := cgroupRoot
	if version == 1 {
		root = memoryCgroupMount()
	}
	return version, filepath.Join(root, strings.TrimPrefix(filepath.Clean("/"+rel), "/")), true
}

// parseProcCgroup picks the memory cgroup of a process from /proc/PID/cgroup.
// It prefers the v1 memory controller when both hierarchies are present.
func parseProcCgroup(s string) (version int, path string, ok bool) {
	unified := ""
	for _, line := range strings.Split(s, "\n") {
		f := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(f) != 3 {
			continue
		}
		if f[0] == "0" && f[1] == "" {
			unified = f[2]
			continue
		}
		for _, c := range strings.Split(f[1], ",") {
			if c == "memory" {
				return 1, f[2], true
			}
		}
	}
	if unified != "" {
		return 2, unified, true
	}
	return 0, "", false
}

// parseStat reads the key/number pairs of a cgroup's *.stat files.
func parseStat(s string) map[string]int64 {
	out := map[string]int64{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
			out[f[0]] = n
		}
	}
	return out
}

// memoryCgroupMount returns where the v1 memory controller is mounted.
func memoryCgroupMount() string {
	fallback := filepath.Join(cgroupRoot, "memory")
	b, err := os.ReadFile(filepath.Join(procRoot, "self", "mountinfo"))
	if err != nil {
		return fallback
	}
	for _, line := range strings.Split(string(b), "\n") {
		before, after, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		bf, af := strings.Fields(before), strings.Fields(after)
		if len(bf) < 5 || len(af) < 3 || af[0] != "cgroup" {
			continue
		}
		for _, opt := range strings.Split(af[2], ",") {
			if opt == "memory" {
				return bf[4]
			}
		}
	}
	return fallback
}

// dirBytes is the size of a folder, 0 if it can't be read.
func dirBytes(path string) int64 {
	// du fails when a file is deleted while it counts, but still prints the sum
	out, _ := output("du", "-sb", path)
	size, _, _ := strings.Cut(out, "\t")
	n, _ := strconv.ParseInt(size, 10, 64)
	return n
}

// volumeSizes returns the sizes of docker volumes by name.
func volumeSizes(names []string) map[string]int64 {
	dirs := mountpoints(names...)
	sizes := make([]int64, len(names))
	parallel(len(names), func(i int) {
		if dir := dirs[names[i]]; dir != "" {
			sizes[i] = dirBytes(dir)
		}
	})
	out := map[string]int64{}
	for i, n := range names {
		out[n] = sizes[i]
	}
	return out
}

// databaseSizes returns the sizes of Postgres databases by name.
func databaseSizes(names []string) map[string]int64 {
	out := map[string]int64{}
	if len(names) == 0 {
		return out
	}
	rows, _ := psql("SELECT datname, pg_database_size(datname) FROM pg_database WHERE datname IN ('" + strings.Join(names, "', '") + "');")
	for _, line := range strings.Split(rows, "\n") {
		name, size, _ := strings.Cut(line, "|")
		out[name], _ = strconv.ParseInt(size, 10, 64)
	}
	return out
}

// oomKills counts out-of-memory kills of a container since t, from docker's
// event log (the OOMKilled flag is reset when the container restarts).
func oomKills(container string, since time.Time) int {
	out, err := output("docker", "events", "--since", strconv.FormatInt(since.Unix(), 10), "--until", strconv.FormatInt(time.Now().Unix(), 10),
		"--filter", "container="+container, "--filter", "event=oom", "--format", "{{.Time}}")
	if err != nil {
		return 0
	}
	return len(strings.Fields(out))
}

// fillResources adds resource usage to app statuses, and when server is given
// also the shared Postgres usage. It asks once for all of them, since each
// question takes a while.
func fillResources(sts []*proto.AppStatus, server *proto.ServerInfo) {
	var containers, volumes, databases []string
	for _, st := range sts {
		if st.Current != nil && st.State == "running" {
			containers = append(containers, st.Current.Container)
		}
		volumes = append(volumes, volumeNames(&st.App)...)
		if st.Database != nil {
			databases = append(databases, st.Database.Name)
		}
	}
	var stats map[string]containerStats
	var volumeBytes, databaseBytes map[string]int64
	var wg sync.WaitGroup
	wg.Go(func() {
		if server != nil {
			if cst, err := inspectContainer(pgContainer); err == nil && cst.Status == "running" {
				containers = append(containers, pgContainer)
			}
		}
		stats = statsFor(containers)
	})
	wg.Go(func() { volumeBytes = volumeSizes(volumes) })
	wg.Go(func() { databaseBytes = databaseSizes(databases) })
	wg.Wait()
	for _, st := range sts {
		r := &proto.Resources{MemLimitBytes: memoryBytes(st.Memory)}
		for _, v := range volumeNames(&st.App) {
			r.VolumeBytes += volumeBytes[v]
		}
		if st.Database != nil {
			r.DatabaseBytes = databaseBytes[st.Database.Name]
		}
		if st.Current != nil {
			if cs, ok := stats[st.Current.Container]; ok {
				r.CPUPercent, r.MemBytes = cs.cpu, cs.mem
			}
		}
		st.Resources = r
	}
	if cs, ok := stats[pgContainer]; ok && server != nil {
		server.Postgres = &proto.Resources{CPUPercent: cs.cpu, MemBytes: cs.mem}
	}
}

// hostResources fills the server-wide numbers of info.
func hostResources(info *proto.ServerInfo) {
	info.CPUs = runtime.NumCPU()
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		info.Load1, _ = strconv.ParseFloat(strings.Fields(string(b))[0], 64)
	}
	if f, err := os.Open("/proc/meminfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 2 {
				continue
			}
			kb, _ := strconv.ParseInt(fields[1], 10, 64)
			switch fields[0] {
			case "MemTotal:":
				info.MemTotal = kb << 10
			case "MemAvailable:":
				info.MemAvailable = kb << 10
			}
		}
		f.Close()
	}
	var fs syscall.Statfs_t
	if syscall.Statfs("/", &fs) == nil {
		info.DiskTotal = int64(fs.Blocks) * int64(fs.Bsize)
		info.DiskFree = int64(fs.Bavail) * int64(fs.Bsize)
	}
}
