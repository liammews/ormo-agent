package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type dockerPrevStat struct {
	at       time.Time
	cpuTotal uint64
	sysTotal uint64
	netRx    uint64
	netTx    uint64
}

type DockerCollector struct {
	baseURL string
	client  *http.Client
	mu      sync.Mutex
	prev    map[string]dockerPrevStat
	// Docker's event log, from the first ContainerDeaths call.
	events *dockerEventState
}

func NewDockerCollector() *DockerCollector {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("ORMO_DISABLE_DOCKER")), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("ORMO_DISABLE_DOCKER")), "true") {
		return nil
	}

	rawHost := strings.TrimSpace(os.Getenv("ORMO_DOCKER_HOST"))
	if rawHost == "" {
		rawHost = strings.TrimSpace(os.Getenv("DOCKER_HOST"))
	}

	var socketPath string
	var baseURL string

	if rawHost == "" {
		const defaultSock = "/var/run/docker.sock"
		if _, err := os.Stat(defaultSock); err != nil {
			return nil
		}
		socketPath = defaultSock
		baseURL = "http://docker"
	} else if strings.HasPrefix(rawHost, "unix://") {
		socketPath = strings.TrimPrefix(rawHost, "unix://")
		if socketPath == "" {
			socketPath = "/var/run/docker.sock"
		}
		if _, err := os.Stat(socketPath); err != nil {
			return nil
		}
		baseURL = "http://docker"
	} else if strings.HasPrefix(rawHost, "tcp://") {
		baseURL = "http://" + strings.TrimPrefix(rawHost, "tcp://")
	} else if strings.HasPrefix(rawHost, "http://") || strings.HasPrefix(rawHost, "https://") {
		baseURL = strings.TrimRight(rawHost, "/")
	} else if strings.HasPrefix(rawHost, "/") {
		if _, err := os.Stat(rawHost); err != nil {
			return nil
		}
		socketPath = rawHost
		baseURL = "http://docker"
	} else {
		baseURL = "http://" + rawHost
	}

	transport := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     30 * time.Second,
	}
	if socketPath != "" {
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		}
	} else {
		if _, err := url.Parse(baseURL); err != nil {
			return nil
		}
	}

	return &DockerCollector{
		baseURL: baseURL,
		client: &http.Client{
			Transport: dockerAllowlist{transport},
			Timeout:   3 * time.Second,
		},
		prev: make(map[string]dockerPrevStat),
	}
}

type dockerContainerListItem struct {
	ID     string   `json:"Id"`
	Names  []string `json:"Names"`
	Image  string   `json:"Image"`
	State  string   `json:"State"`
	Status string   `json:"Status"`
	Ports  []struct {
		IP          string `json:"IP"`
		PrivatePort uint16 `json:"PrivatePort"`
		PublicPort  uint16 `json:"PublicPort"`
		Type        string `json:"Type"`
	} `json:"Ports"`
}

type dockerStatsResponse struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage  uint64   `json:"total_usage"`
			PercpuUsage []uint64 `json:"percpu_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs     uint32 `json:"online_cpus"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
}

func (d *DockerCollector) Collect(ctx context.Context) []ContainerSample {
	if d == nil {
		return []ContainerSample{}
	}

	cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	list, err := d.listContainers(cctx)
	if err != nil || len(list) == 0 {
		return []ContainerSample{}
	}

	if len(list) > 100 {
		list = list[:100]
	}

	now := time.Now()
	results := make([]ContainerSample, len(list))
	alive := make(map[string]struct{}, len(list))
	for _, c := range list {
		alive[c.ID] = struct{}{}
	}

	const maxWorkers = 6
	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup

	for i, item := range list {
		wg.Add(1)
		go func(idx int, c dockerContainerListItem) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			shortID := c.ID
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}
			name := shortID
			if len(c.Names) > 0 {
				name = strings.TrimPrefix(c.Names[0], "/")
			}
			cleanStatus, health := parseDockerStatus(c.Status)

			sample := ContainerSample{
				ID:     shortID,
				Name:   name,
				Image:  cleanDockerImage(c.Image),
				State:  strings.ToLower(c.State),
				Status: cleanStatus,
				Health: health,
				Ports:  formatDockerPorts(c.Ports),
			}

			if stats, err := d.fetchStats(cctx, c.ID); err == nil && stats != nil {
				d.applyStats(c.ID, now, stats, &sample)
			}

			results[idx] = sample
		}(i, item)
	}
	wg.Wait()

	// Evict stopped containers from previous-sample cache.
	d.mu.Lock()
	for id := range d.prev {
		if _, ok := alive[id]; !ok {
			delete(d.prev, id)
		}
	}
	d.mu.Unlock()

	sort.Slice(results, func(i, j int) bool {
		return strings.ToLower(results[i].Name) < strings.ToLower(results[j].Name)
	})
	return results
}

func (d *DockerCollector) listContainers(ctx context.Context) ([]dockerContainerListItem, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/containers/json?all=0", nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("docker list HTTP %d", resp.StatusCode)
	}

	var list []dockerContainerListItem
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&list); err != nil {
		return nil, err
	}
	return list, nil
}

func (d *DockerCollector) fetchStats(ctx context.Context, id string) (*dockerStatsResponse, error) {
	endpoint := fmt.Sprintf("%s/containers/%s/stats?stream=false&one-shot=true", d.baseURL, url.PathEscape(id))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("docker stats HTTP %d", resp.StatusCode)
	}

	var stats dockerStatsResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&stats); err != nil {
		return nil, err
	}
	return &stats, nil
}

func (d *DockerCollector) applyStats(id string, now time.Time, stats *dockerStatsResponse, out *ContainerSample) {
	// Memory usage matching `docker stats` (subtract reclaimable page cache).
	memUsed := stats.MemoryStats.Usage
	if stats.MemoryStats.Stats != nil {
		if inactiveFile, ok := stats.MemoryStats.Stats["inactive_file"]; ok && memUsed >= inactiveFile {
			memUsed -= inactiveFile
		} else if totalInactiveFile, ok := stats.MemoryStats.Stats["total_inactive_file"]; ok && memUsed >= totalInactiveFile {
			memUsed -= totalInactiveFile
		} else if cache, ok := stats.MemoryStats.Stats["cache"]; ok && memUsed >= cache {
			memUsed -= cache
		}
	}
	out.MemUsedBytes = memUsed
	out.MemLimitBytes = stats.MemoryStats.Limit

	var rxTotal, txTotal uint64
	for _, netStat := range stats.Networks {
		rxTotal += netStat.RxBytes
		txTotal += netStat.TxBytes
	}

	cpuTotal := stats.CPUStats.CPUUsage.TotalUsage
	sysTotal := stats.CPUStats.SystemCPUUsage
	onlineCPUs := float64(stats.CPUStats.OnlineCPUs)
	if onlineCPUs <= 0 {
		onlineCPUs = float64(len(stats.CPUStats.CPUUsage.PercpuUsage))
	}
	if onlineCPUs <= 0 {
		onlineCPUs = 1
	}

	d.mu.Lock()
	prev, hasPrev := d.prev[id]
	d.prev[id] = dockerPrevStat{
		at:       now,
		cpuTotal: cpuTotal,
		sysTotal: sysTotal,
		netRx:    rxTotal,
		netTx:    txTotal,
	}
	d.mu.Unlock()

	if !hasPrev {
		return
	}

	dt := now.Sub(prev.at).Seconds()
	if dt <= 0 {
		return
	}

	if cpuTotal >= prev.cpuTotal {
		cpuDelta := float64(cpuTotal - prev.cpuTotal)
		if sysTotal > prev.sysTotal {
			sysDelta := float64(sysTotal - prev.sysTotal)
			out.CPUPct = round2((cpuDelta / sysDelta) * onlineCPUs * 100.0)
		} else {
			// Fallback when system_cpu_usage isn't populated: nanoseconds of CPU / wall nanoseconds.
			out.CPUPct = round2((cpuDelta / (dt * 1e9)) * 100.0)
		}
	}
	if rxTotal >= prev.netRx {
		out.NetRxBps = round2(float64(rxTotal-prev.netRx) / dt)
	}
	if txTotal >= prev.netTx {
		out.NetTxBps = round2(float64(txTotal-prev.netTx) / dt)
	}
}

func parseDockerStatus(raw string) (string, string) {
	status := strings.TrimSpace(raw)
	health := "none"
	lower := strings.ToLower(status)
	switch {
	case strings.Contains(lower, "(healthy)"):
		health = "healthy"
		status = strings.TrimSpace(strings.ReplaceAll(status, "(healthy)", ""))
	case strings.Contains(lower, "(unhealthy)"):
		health = "unhealthy"
		status = strings.TrimSpace(strings.ReplaceAll(status, "(unhealthy)", ""))
	case strings.Contains(lower, "(health: starting)"):
		health = "starting"
		status = strings.TrimSpace(strings.ReplaceAll(status, "(health: starting)", ""))
	}
	return status, health
}

func cleanDockerImage(img string) string {
	img = strings.TrimSpace(img)
	if idx := strings.Index(img, "@sha256:"); idx > 0 {
		return img[:idx]
	}
	if strings.HasPrefix(img, "sha256:") && len(img) > 19 {
		return img[:19]
	}
	return img
}

func formatDockerPorts(ports []struct {
	IP          string `json:"IP"`
	PrivatePort uint16 `json:"PrivatePort"`
	PublicPort  uint16 `json:"PublicPort"`
	Type        string `json:"Type"`
}) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(ports))
	for _, p := range ports {
		if p.PublicPort == 0 {
			continue
		}
		var label string
		if p.IP == "" || p.IP == "0.0.0.0" || p.IP == "::" {
			label = ":" + strconv.Itoa(int(p.PublicPort))
		} else {
			label = p.IP + ":" + strconv.Itoa(int(p.PublicPort))
		}
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		out = append(out, label)
		if len(out) >= 6 {
			break
		}
	}
	sort.Strings(out)
	return out
}
