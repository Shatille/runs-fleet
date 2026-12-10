package testboxguest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/prometheus/procfs"
)

const linuxGuest = runtime.GOOS == "linux"

// HostStats reports workspace disk capacity and the busiest processes in a single sample.
type HostStats struct {
	DiskAvailableBytes   uint64        `json:"disk_available_bytes"`
	MemoryAvailableBytes *uint64       `json:"memory_available_bytes,omitempty"`
	LoadAverage          []float64     `json:"load_average,omitempty"`
	Processes            []ProcessStat `json:"processes"`
}

// ProcessStat is one row of a CPU-ranked process snapshot.
type ProcessStat struct {
	PID        int     `json:"pid"`
	CPUPercent float64 `json:"cpu_percent"`
	RSSKiB     *uint64 `json:"rss_kib,omitempty"`
	Command    string  `json:"command"`
}

func (g *Guest) hostStats(ctx context.Context) Result {
	var disk syscall.Statfs_t
	if err := syscall.Statfs(g.dir, &disk); err != nil {
		return failure(err)
	}
	stats := HostStats{DiskAvailableBytes: uint64(disk.Bsize) * disk.Bavail}
	if linuxGuest {
		fs, err := procfs.NewDefaultFS()
		if err != nil {
			return failure(err)
		}
		load, err := fs.LoadAvg()
		if err != nil {
			return failure(err)
		}
		stats.LoadAverage = []float64{load.Load1, load.Load5, load.Load15}
		mem, err := fs.Meminfo()
		if err != nil {
			return failure(err)
		}
		stats.MemoryAvailableBytes = mem.MemAvailableBytes
	}
	processes, err := g.processStats(ctx)
	if err != nil {
		return failure(err)
	}
	stats.Processes = processes
	text := g.command(ctx, "", "/bin/sh", "-ec", "uptime; df -Pk .; if test -r /proc/meminfo; then head -n 5 /proc/meminfo; fi")
	if text.Code != 0 {
		return text
	}
	var output limitedOutput
	_, _ = io.WriteString(&output, text.Output)
	_, _ = io.WriteString(&output, "PID %CPU RSS COMMAND\n")
	for _, p := range stats.Processes {
		rss := "-"
		if p.RSSKiB != nil {
			rss = strconv.FormatUint(*p.RSSKiB, 10)
		}
		_, _ = fmt.Fprintf(&output, "%d %.1f %s %s\n", p.PID, p.CPUPercent, rss, p.Command)
	}
	return Result{Output: output.buffer.String(), Truncated: output.truncated || text.Truncated, HostStats: &stats}
}

func (g *Guest) processStats(ctx context.Context) ([]ProcessStat, error) {
	fieldsSpec := "pid=,pcpu=,comm="
	if linuxGuest {
		fieldsSpec = "pid=,pcpu=,rss=,comm="
	}
	cmd := exec.CommandContext(ctx, "ps", "-A", "-o", fieldsSpec)
	cmd.Dir = g.dir
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stderr limitedOutput
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	processes, readErr := rankProcesses(stdout, linuxGuest)
	if readErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		return nil, fmt.Errorf("ps: %w: %s", waitErr, stderr.buffer.String())
	}
	if len(processes) == 0 {
		return nil, fmt.Errorf("ps returned no processes: %s", stderr.buffer.String())
	}
	return processes, nil
}

func rankProcesses(input io.Reader, withRSS bool) ([]ProcessStat, error) {
	const count = 16
	top := make([]ProcessStat, 0, count)
	rows := bufio.NewScanner(input)
	rows.Buffer(make([]byte, 4096), MaxOutput)
	for rows.Scan() {
		fields := strings.Fields(rows.Text())
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 3 || (withRSS && len(fields) < 4) {
			return nil, errors.New("incomplete ps row")
		}
		pid, pidErr := strconv.Atoi(fields[0])
		cpu, cpuErr := strconv.ParseFloat(fields[1], 64)
		if err := errors.Join(pidErr, cpuErr); err != nil {
			return nil, fmt.Errorf("reading ps output: %w", err)
		}
		at := sort.Search(len(top), func(i int) bool { return top[i].CPUPercent < cpu })
		if at == count {
			continue
		}
		p := ProcessStat{PID: pid, CPUPercent: cpu}
		fields = fields[2:]
		if withRSS {
			rss, err := strconv.ParseUint(fields[0], 10, 64)
			if err != nil {
				return nil, err
			}
			p.RSSKiB = &rss
			fields = fields[1:]
		}
		p.Command = strings.Join(fields, " ")
		if len(top) < count {
			top = append(top, ProcessStat{})
		}
		copy(top[at+1:], top[at:])
		top[at] = p
	}
	return top, rows.Err()
}
