package main

import (
	"context"
	"encoding/json"
	"log"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
)

const (
	statsTimeout    = 10 * time.Second
	maxStatsWorkers = 16
)

func (a *agent) collectSystem(cpuUsage float64) SystemInfo {
	info := SystemInfo{Hostname: a.hostname, CPUUsage: cpuUsage}

	var kernelArch string
	if hostStat, err := host.Info(); err == nil {
		info.OS = hostStat.OS
		info.Platform = hostStat.Platform
		info.Uptime = hostStat.Uptime
		kernelArch = hostStat.KernelArch
		if info.Hostname == "" {
			info.Hostname = hostStat.Hostname
		}
	}
	info.Arch = normalizeArch(kernelArch)

	if cores, err := cpu.Counts(true); err == nil {
		info.CPUCores = cores
	}

	if memStat, err := mem.VirtualMemory(); err == nil {
		info.MemTotal = memStat.Total
		info.MemUsed = memStat.Used
		info.MemFree = memStat.Free
		info.MemPct = memStat.UsedPercent
	}

	if diskStat, err := disk.Usage(a.cfg.DiskPath); err == nil {
		info.DiskTotal = diskStat.Total
		info.DiskUsed = diskStat.Used
		if a.diskState.set(true) {
			log.Printf("Disk usage for %q is readable again", a.cfg.DiskPath)
		}
	} else if a.diskState.set(false) {
		log.Printf("Disk usage for DISK_PATH %q failed: %v; reporting zero disk metrics", a.cfg.DiskPath, err)
	}

	return info
}

// normalizeArch maps uname-style machine names onto Go's GOARCH spelling so
// the server stores one consistent value regardless of the agent's platform.
// Unknown values are only lowercased, and a missing kernel arch falls back to
// the architecture the agent was built for.
func normalizeArch(kernelArch string) string {
	arch := strings.ToLower(strings.TrimSpace(kernelArch))
	if arch == "" {
		return runtime.GOARCH
	}
	switch {
	case arch == "x86_64", arch == "amd64":
		return "amd64"
	case arch == "aarch64", arch == "arm64":
		return "arm64"
	case strings.HasPrefix(arch, "armv7"): // armv7l and other armv7 variants
		return "arm"
	default:
		return arch
	}
}

func (a *agent) collectContainers(parent context.Context) []ContainerInfo {
	containers := []ContainerInfo{}
	if a.docker == nil {
		return containers
	}

	ctx, cancel := context.WithTimeout(parent, statsTimeout)
	defer cancel()

	list, err := a.docker.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		if a.dockerState.set(false) {
			log.Printf("Docker unavailable: %v; serving system metrics with an empty container list", err)
		}
		return containers
	}
	if a.dockerState.set(true) {
		log.Printf("Docker is available again; container metrics resumed")
	}

	ids := make([]string, 0, len(list.Items))
	running := make([]int, 0, len(list.Items))
	for _, c := range list.Items {
		containers = append(containers, ContainerInfo{
			ID:     shortID(c.ID),
			Names:  normalizeNames(c.Names),
			Image:  c.Image,
			State:  string(c.State),
			Status: c.Status,
			Ports:  containerPorts(c.Ports),
		})
		if c.State == container.StateRunning {
			running = append(running, len(containers)-1)
			ids = append(ids, c.ID)
		}
	}

	a.fillContainerStats(ctx, containers, ids, running)
	return containers
}

func (a *agent) fillContainerStats(ctx context.Context, containers []ContainerInfo, ids []string, running []int) {
	if len(ids) == 0 {
		return
	}

	workers := maxStatsWorkers
	if len(ids) < workers {
		workers = len(ids)
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				stats, err := a.containerStats(ctx, ids[job])
				if err != nil {
					continue
				}
				idx := running[job]
				containers[idx].CPUUsage = calculateCPUPercent(stats)
				containers[idx].MemoryUsage = calculateMemoryUsage(stats)
			}
		}()
	}

	go func() {
		defer close(jobs)
		for job := range ids {
			select {
			case jobs <- job:
			case <-ctx.Done():
				return
			}
		}
	}()

	wg.Wait()
}

// containerStats requests a non-streaming sample with IncludePreviousSample so
// the daemon takes two samples and populates precpu_stats for the CPU delta.
func (a *agent) containerStats(ctx context.Context, id string) (container.StatsResponse, error) {
	res, err := a.docker.ContainerStats(ctx, id, client.ContainerStatsOptions{
		Stream:                false,
		IncludePreviousSample: true,
	})
	if err != nil {
		return container.StatsResponse{}, err
	}
	defer res.Body.Close()

	var stats container.StatsResponse
	if err := json.NewDecoder(res.Body).Decode(&stats); err != nil {
		return container.StatsResponse{}, err
	}
	return stats, nil
}

func calculateCPUPercent(stats container.StatsResponse) float64 {
	cpuDelta := float64(stats.CPUStats.CPUUsage.TotalUsage) - float64(stats.PreCPUStats.CPUUsage.TotalUsage)
	systemDelta := float64(stats.CPUStats.SystemUsage) - float64(stats.PreCPUStats.SystemUsage)
	if cpuDelta <= 0 || systemDelta <= 0 {
		return 0
	}

	onlineCPUs := stats.CPUStats.OnlineCPUs
	if onlineCPUs == 0 {
		onlineCPUs = uint32(len(stats.CPUStats.CPUUsage.PercpuUsage))
	}
	if onlineCPUs == 0 {
		onlineCPUs = 1
	}

	return (cpuDelta / systemDelta) * float64(onlineCPUs) * 100.0
}

// calculateMemoryUsage mirrors `docker stats`: page cache is not counted as
// used memory.
func calculateMemoryUsage(stats container.StatsResponse) uint64 {
	usage := stats.MemoryStats.Usage
	cache, ok := stats.MemoryStats.Stats["total_inactive_file"] // cgroup v1
	if !ok {
		cache = stats.MemoryStats.Stats["inactive_file"] // cgroup v2
	}
	if cache >= usage {
		return 0
	}
	return usage - cache
}

func containerPorts(ports []container.PortSummary) []string {
	seen := make(map[string]struct{}, len(ports))
	out := []string{}
	for _, p := range ports {
		if p.PublicPort == 0 {
			continue
		}
		port := p.Type + ":" + strconv.Itoa(int(p.PublicPort))
		if _, ok := seen[port]; ok {
			continue
		}
		seen[port] = struct{}{}
		out = append(out, port)
	}
	return out
}

func shortID(id string) string {
	const length = 12
	if len(id) > length {
		return id[:length]
	}
	return id
}

// normalizeNames keeps the JSON shape stable: a nil slice would encode as null.
func normalizeNames(names []string) []string {
	if names == nil {
		return []string{}
	}
	return names
}
