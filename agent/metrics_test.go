package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"sort"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func TestCalculateCPUPercent(t *testing.T) {
	tests := []struct {
		name  string
		stats container.StatsResponse
		want  float64
	}{
		{
			name: "cgroup v2 uses online_cpus",
			stats: container.StatsResponse{
				CPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 1500},
					SystemUsage: 11000,
					OnlineCPUs:  4,
				},
				PreCPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 500},
					SystemUsage: 10000,
				},
			},
			// (1000 / 1000) * 4 * 100
			want: 400,
		},
		{
			name: "cgroup v1 falls back to percpu length",
			stats: container.StatsResponse{
				CPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 1500, PercpuUsage: make([]uint64, 8)},
					SystemUsage: 11000,
				},
				PreCPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 500},
					SystemUsage: 10000,
				},
			},
			// (1000 / 1000) * 8 * 100
			want: 800,
		},
		{
			name: "no online cpus and no percpu falls back to one",
			stats: container.StatsResponse{
				CPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 200},
					SystemUsage: 200,
				},
				PreCPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 100},
					SystemUsage: 100,
				},
			},
			want: 100,
		},
		{
			name: "zero cpu delta",
			stats: container.StatsResponse{
				CPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 1000},
					SystemUsage: 2000,
					OnlineCPUs:  2,
				},
				PreCPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 1000},
					SystemUsage: 1000,
				},
			},
			want: 0,
		},
		{
			name: "negative system delta",
			stats: container.StatsResponse{
				CPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 2000},
					SystemUsage: 1000,
					OnlineCPUs:  2,
				},
				PreCPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 1000},
					SystemUsage: 2000,
				},
			},
			want: 0,
		},
		{
			name: "negative cpu delta",
			stats: container.StatsResponse{
				CPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 500},
					SystemUsage: 2000,
					OnlineCPUs:  2,
				},
				PreCPUStats: container.CPUStats{
					CPUUsage:    container.CPUUsage{TotalUsage: 1000},
					SystemUsage: 1000,
				},
			},
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateCPUPercent(tt.stats)
			if math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("calculateCPUPercent() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCalculateMemoryUsage(t *testing.T) {
	tests := []struct {
		name  string
		stats container.StatsResponse
		want  uint64
	}{
		{
			name: "cgroup v2 subtracts inactive_file",
			stats: container.StatsResponse{
				MemoryStats: container.MemoryStats{
					Usage: 1000,
					Stats: map[string]uint64{"inactive_file": 300},
				},
			},
			want: 700,
		},
		{
			name: "cgroup v1 subtracts total_inactive_file",
			stats: container.StatsResponse{
				MemoryStats: container.MemoryStats{
					Usage: 1000,
					Stats: map[string]uint64{"total_inactive_file": 400},
				},
			},
			want: 600,
		},
		{
			name: "cache larger than usage clamps to zero",
			stats: container.StatsResponse{
				MemoryStats: container.MemoryStats{
					Usage: 1000,
					Stats: map[string]uint64{"inactive_file": 2000},
				},
			},
			want: 0,
		},
		{
			name: "no cache stats",
			stats: container.StatsResponse{
				MemoryStats: container.MemoryStats{Usage: 1234},
			},
			want: 1234,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := calculateMemoryUsage(tt.stats); got != tt.want {
				t.Errorf("calculateMemoryUsage() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestContainerPortsDedupe(t *testing.T) {
	ports := []container.PortSummary{
		{PublicPort: 8080, PrivatePort: 80, Type: "tcp"},
		{PublicPort: 8080, PrivatePort: 80, Type: "tcp"}, // IPv6 duplicate
		{PublicPort: 53, PrivatePort: 53, Type: "udp"},
		{PrivatePort: 443, Type: "tcp"}, // not published
	}

	got := containerPorts(ports)
	want := []string{"tcp:8080", "udp:53"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("containerPorts() = %v, want %v", got, want)
	}

	if empty := containerPorts(nil); empty == nil || len(empty) != 0 {
		t.Errorf("containerPorts(nil) = %v, want empty non-nil slice", empty)
	}
}

func TestShortID(t *testing.T) {
	tests := []struct {
		id   string
		want string
	}{
		{"0123456789abcdef0123456789abcdef", "0123456789ab"},
		{"0123456789ab", "0123456789ab"},
		{"abc", "abc"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := shortID(tt.id); got != tt.want {
			t.Errorf("shortID(%q) = %q, want %q", tt.id, got, tt.want)
		}
	}
}

func TestNormalizeNamesSerializesAsArray(t *testing.T) {
	if got := normalizeNames(nil); got == nil {
		t.Fatal("normalizeNames(nil) = nil, want empty non-nil slice")
	}

	data, err := json.Marshal(ContainerInfo{Names: normalizeNames(nil)})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if got := string(raw["names"]); got != "[]" {
		t.Errorf("names JSON = %s, want []", got)
	}
}

func TestEmptyContainersSerializeAsArray(t *testing.T) {
	a := &agent{cfg: config{DiskPath: "/"}}
	containers := a.collectContainers(context.Background())
	if containers == nil {
		t.Fatal("collectContainers returned nil, want empty slice")
	}

	data, err := json.Marshal(MetricsResponse{System: SystemInfo{Hostname: "h"}, Containers: containers})
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Containers []ContainerInfo `json:"containers"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if raw.Containers == nil {
		t.Fatalf("containers decoded as null, want []; JSON: %s", data)
	}
	if string(data) != `{"system":{"hostname":"h","os":"","platform":"","arch":"","uptime_seconds":0,"cpu_usage_percent":0,"cpu_cores":0,"mem_total":0,"mem_used":0,"mem_free":0,"mem_percent":0,"disk_total":0,"disk_used":0},"containers":[]}` {
		t.Errorf("unexpected JSON: %s", data)
	}
}

func TestMetricsHandlerEmptyContainers(t *testing.T) {
	a := &agent{cfg: config{DiskPath: "/"}, hostname: "test-host"}
	rr := httptest.NewRecorder()
	a.handleMetrics(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var raw struct {
		Containers []ContainerInfo `json:"containers"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&raw); err != nil {
		t.Fatalf("failed to decode metrics JSON: %v", err)
	}
	if raw.Containers == nil {
		t.Error("containers field decoded as null, want []")
	}
}

func TestNormalizeArch(t *testing.T) {
	tests := []struct {
		name       string
		kernelArch string
		want       string
	}{
		{"x86_64", "x86_64", "amd64"},
		{"amd64 stays amd64", "amd64", "amd64"},
		{"aarch64", "aarch64", "arm64"},
		{"arm64 stays arm64", "arm64", "arm64"},
		{"armv7l", "armv7l", "arm"},
		{"armv7 prefix", "armv7hl", "arm"},
		{"unknown is lowercased", "RISCV64", "riscv64"},
		{"surrounding whitespace is trimmed", " x86_64 ", "amd64"},
		{"empty falls back to build arch", "", runtime.GOARCH},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeArch(tt.kernelArch); got != tt.want {
				t.Errorf("normalizeArch(%q) = %q, want %q", tt.kernelArch, got, tt.want)
			}
		})
	}
}

func TestMetricsResponseIncludesArch(t *testing.T) {
	a := &agent{cfg: config{DiskPath: "/"}, hostname: "test-host"}
	rr := httptest.NewRecorder()
	a.handleMetrics(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rr.Code)
	}

	var raw struct {
		System map[string]json.RawMessage `json:"system"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&raw); err != nil {
		t.Fatalf("failed to decode metrics JSON: %v", err)
	}
	value, ok := raw.System["arch"]
	if !ok {
		t.Fatal("system object is missing the arch field")
	}
	var arch string
	if err := json.Unmarshal(value, &arch); err != nil {
		t.Fatalf("decoding arch: %v", err)
	}
	if arch == "" {
		t.Error("arch is empty, want the host or build architecture")
	}
}

func TestJSONFieldNames(t *testing.T) {
	data, err := json.Marshal(MetricsResponse{
		System:     SystemInfo{},
		Containers: []ContainerInfo{{}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}

	var system map[string]json.RawMessage
	if err := json.Unmarshal(top["system"], &system); err != nil {
		t.Fatal(err)
	}

	assertKeys := func(name string, got map[string]json.RawMessage, want []string) {
		keys := make([]string, 0, len(got))
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		sort.Strings(want)
		if !reflect.DeepEqual(keys, want) {
			t.Errorf("%s keys = %v, want %v", name, keys, want)
		}
	}

	assertKeys("system", system, []string{
		"hostname", "os", "platform", "arch", "uptime_seconds", "cpu_usage_percent", "cpu_cores",
		"mem_total", "mem_used", "mem_free", "mem_percent", "disk_total", "disk_used",
	})

	var containers []map[string]json.RawMessage
	if err := json.Unmarshal(data, &struct {
		Containers *[]map[string]json.RawMessage `json:"containers"`
	}{Containers: &containers}); err != nil {
		t.Fatal(err)
	}
	if len(containers) != 1 {
		t.Fatalf("got %d containers, want 1", len(containers))
	}
	assertKeys("container", containers[0], []string{
		"id", "names", "image", "state", "status", "ports", "memory_usage", "cpu_usage",
	})
}
