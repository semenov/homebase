package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseProcCgroup(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		version int
		path    string
		ok      bool
	}{
		{"v2", "0::/system.slice/docker-abc.scope\n", 2, "/system.slice/docker-abc.scope", true},
		{"v2 root", "0::/\n", 2, "/", true},
		{"v1", "12:cpuset:/docker/abc\n5:memory:/docker/abc\n", 1, "/docker/abc", true},
		{"v1 controllers", "5:cpu,memory:/kubepods/pod1\n", 1, "/kubepods/pod1", true},
		{"hybrid prefers v1 memory", "0::/user.slice\n5:memory:/docker/abc\n", 1, "/docker/abc", true},
		{"v2 with other v1 controllers", "3:cpu,cpuacct:/x\n0::/system.slice/docker-abc.scope\n", 2, "/system.slice/docker-abc.scope", true},
		{"none", "3:cpu,cpuacct:/x\n", 0, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, p, ok := parseProcCgroup(c.in)
			if v != c.version || p != c.path || ok != c.ok {
				t.Fatalf("got (%d, %q, %v), want (%d, %q, %v)", v, p, ok, c.version, c.path, c.ok)
			}
		})
	}
}

func TestParseMemoryStat(t *testing.T) {
	stat := parseStat(`anon 25391104
file 479313920
kernel 8376320
inactive_file 479277056
active_file 36864
hierarchical_memory_limit 1073741824
bad line here
`)
	if got, want := stat["anon"], int64(25391104); got != want {
		t.Errorf("anon = %d, want %d", got, want)
	}
	if got, want := stat["inactive_file"], int64(479277056); got != want {
		t.Errorf("inactive_file = %d, want %d", got, want)
	}
	if got, want := stat["hierarchical_memory_limit"], int64(1073741824); got != want {
		t.Errorf("hierarchical_memory_limit = %d, want %d", got, want)
	}
	if _, ok := stat["bad"]; ok {
		t.Error("malformed line was parsed")
	}
}

func TestCgroupMemoryWorkingSet(t *testing.T) {
	oldProc, oldCgroup := procRoot, cgroupRoot
	t.Cleanup(func() { procRoot, cgroupRoot = oldProc, oldCgroup })
	dir := t.TempDir()
	procRoot = filepath.Join(dir, "proc")
	cgroupRoot = filepath.Join(dir, "cgroup")

	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// v2: memory.current minus file cache, plus shmem; active and inactive file
	// cache are both excluded.
	cg := filepath.Join(cgroupRoot, "system.slice/docker-abc.scope")
	write(filepath.Join(procRoot, "123", "cgroup"), "0::/system.slice/docker-abc.scope\n")
	write(filepath.Join(cg, "memory.current"), "513081344\n")
	write(filepath.Join(cg, "memory.stat"), "anon 25391104\nfile 479313920\nshmem 0\ninactive_file 479277056\nactive_file 36864\n")
	if got, ok := cgroupMemory(123); !ok || got != 513081344-479313920 {
		t.Fatalf("v2 cgroupMemory = %d, %v; want %d, true", got, ok, 513081344-479313920)
	}

	// File cache larger than usage clamps to zero.
	write(filepath.Join(cg, "memory.current"), "100\n")
	write(filepath.Join(cg, "memory.stat"), "file 200\nshmem 0\n")
	if got, ok := cgroupMemory(123); !ok || got != 0 {
		t.Fatalf("clamped cgroupMemory = %d, %v; want 0, true", got, ok)
	}

	// Missing file leaves it to the docker stats fallback.
	write(filepath.Join(cg, "memory.current"), "100\n")
	write(filepath.Join(cg, "memory.stat"), "anon 100\n")
	if got, ok := cgroupMemory(123); ok {
		t.Fatalf("cgroupMemory without file = %d, true; want false", got)
	}

	// v1: memory.usage_in_bytes minus cache plus shmem, mount from mountinfo.
	mount := filepath.Join(dir, "cgroup-memory")
	cg1 := filepath.Join(mount, "docker", "abc")
	write(filepath.Join(procRoot, "456", "cgroup"), "12:cpuset:/docker/abc\n5:memory:/docker/abc\n")
	write(filepath.Join(procRoot, "self", "mountinfo"),
		"30 24 0:26 / "+mount+" rw,nosuid,nodev,noexec,relatime shared:10 - cgroup cgroup rw,memory\n")
	write(filepath.Join(cg1, "memory.usage_in_bytes"), "1000\n")
	write(filepath.Join(cg1, "memory.stat"), "total_cache 500\ntotal_shmem 100\n")
	if got, ok := cgroupMemory(456); !ok || got != 600 {
		t.Fatalf("v1 cgroupMemory = %d, %v; want 600, true", got, ok)
	}

	// Postgres shared memory stays in the result while its file cache is dropped.
	cgpg := filepath.Join(cgroupRoot, "system.slice/docker-pg.scope")
	write(filepath.Join(procRoot, "789", "cgroup"), "0::/system.slice/docker-pg.scope\n")
	write(filepath.Join(cgpg, "memory.current"), "74973184\n")
	write(filepath.Join(cgpg, "memory.stat"), "anon 5709824\nshmem 32473088\nfile 63668224\ninactive_file 23547904\nactive_file 7647232\n")
	if got, ok := cgroupMemory(789); !ok || got != 74973184-63668224+32473088 {
		t.Fatalf("postgres cgroupMemory = %d, %v; want %d, true", got, ok, 74973184-63668224+32473088)
	}
}

func TestStatsFor(t *testing.T) {
	oldProc, oldCgroup, oldSample := procRoot, cgroupRoot, cpuSample
	t.Cleanup(func() { procRoot, cgroupRoot, cpuSample = oldProc, oldCgroup, oldSample })
	dir := t.TempDir()
	procRoot, cgroupRoot, cpuSample = filepath.Join(dir, "proc"), filepath.Join(dir, "cgroup"), 400*time.Millisecond
	write := func(path, text string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Error(err)
		}
	}
	write(filepath.Join(procRoot, "11", "cgroup"), "0::/web\n")
	web := filepath.Join(cgroupRoot, "web")
	write(filepath.Join(web, "memory.current"), "1000\n")
	write(filepath.Join(web, "memory.stat"), "file 300\nshmem 100\n")
	write(filepath.Join(web, "cpu.stat"), "usage_usec 5000000\nuser_usec 1\n")
	// web has a cgroup, old can only be asked of docker, gone has just stopped
	fakeCommands(t, map[string]string{"docker": `case "$*" in
inspect*) echo "/web 11"; echo "/old 0"; exit 1;;
"stats --no-stream --format {{json .}} old gone") echo '{"Name":"old","CPUPerc":"1.50%","MemUsage":"2KiB / 1GiB"}';;
*) echo "$*" >&2; exit 1;;
esac`})
	// it uses half a processor
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for start := time.Now(); ; time.Sleep(5 * time.Millisecond) {
			select {
			case <-stop:
				return
			default:
			}
			write(filepath.Join(web, "cpu.stat.new"), fmt.Sprintf("usage_usec %d\n", 5000000+time.Since(start).Microseconds()/2))
			os.Rename(filepath.Join(web, "cpu.stat.new"), filepath.Join(web, "cpu.stat"))
		}
	}()
	got := statsFor([]string{"web", "old", "gone"})
	close(stop)
	<-stopped
	if s := got["web"]; s.mem != 800 || s.cpu < 25 || s.cpu > 75 {
		t.Errorf("web: %+v", s)
	}
	if s := got["old"]; s.mem != 2048 || s.cpu != 1.5 {
		t.Errorf("old: %+v", s)
	}
	if _, ok := got["gone"]; ok || len(got) != 2 {
		t.Errorf("got %v", got)
	}
}
