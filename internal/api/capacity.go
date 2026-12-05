package api

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// Capacity (E-357): whether the cell has room, and if not, the least a
// machine added should bring. All by rule, from what the pods request and
// what the machines used at their peak over a week (E-87) and how fast
// the disks fill (E-266).
const (
	// busy is the share of memory or processor the cell may need at its
	// peak before it should grow: the rest absorbs a spike and a move.
	busy = 0.8
	// diskFull is Longhorn's line; a disk that passes it within diskSoon
	// days, or is past diskBusy now, should grow.
	diskFull, diskBusy, diskSoon = 0.75, 0.65, 30.0
)

// resourceRoom is memory (bytes) or processor (cores) on the ready machines.
type resourceRoom struct {
	Size float64 `json:"size"`
	// Reserved is what the pods of the apps and the platform request.
	Reserved float64 `json:"reserved"`
	// Peak is the most in use at once over the last 7 days; absent without
	// the metrics store.
	Peak *float64 `json:"peak,omitempty"`
}

// need is what the cell needs of it: the reservations, or the peak.
func (r resourceRoom) need() float64 { return max(r.Reserved, ptrOr(r.Peak)) }

func ptrOr(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

type diskRoom struct {
	Size int64 `json:"size"`
	Used int64 `json:"used"`
	// Growth is how many bytes a day the disks grow together (E-266).
	Growth int64 `json:"growth"`
}

type capacityView struct {
	Enough  bool         `json:"enough"`
	Summary string       `json:"summary"`
	Memory  resourceRoom `json:"memory"`
	CPU     resourceRoom `json:"cpu"`
	Disk    *diskRoom    `json:"disk,omitempty"`
	// Add is the least a machine added should bring; absent with resourceRoom.
	Add *addition `json:"add,omitempty"`
	// Spare names the machine whose loss the others could not absorb.
	Spare   *spare   `json:"spare,omitempty"`
	Reasons []string `json:"reasons"`
}

type addition struct {
	Memory int64 `json:"memory,omitempty"`
	CPU    int   `json:"cpu,omitempty"`
	Disk   int64 `json:"disk,omitempty"`
}

// spare: if Machine failed, Apps (their memory requests) would not fit on
// the others by Short bytes.
type spare struct {
	Machine string   `json:"machine"`
	Apps    []string `json:"apps"`
	Short   int64    `json:"short"`
}

// machineLoad is what a ready machine has and what its pods request.
type machineLoad struct {
	Name           string
	Server         bool
	Memory, CPU    float64 // allocatable
	MemReq, CPUReq float64
	// AppMem is what the apps' pods on it request, by app.
	AppMem map[string]float64
}

// judge applies the rule to the machines, the week's peaks and the disks.
func judge(machines []machineLoad, memPeak, cpuPeak *float64, disk *diskRoom) capacityView {
	v := capacityView{Memory: resourceRoom{Peak: memPeak}, CPU: resourceRoom{Peak: cpuPeak}, Disk: disk, Reasons: []string{}}
	for _, m := range machines {
		v.Memory.Size += m.Memory
		v.Memory.Reserved += m.MemReq
		v.CPU.Size += m.CPU
		v.CPU.Reserved += m.CPUReq
	}
	add := addition{}
	if need := v.Memory.need(); need > busy*v.Memory.Size {
		add.Memory = upGiB(need/busy - v.Memory.Size)
		v.Reasons = append(v.Reasons, fmt.Sprintf("Memory: the cell needs %s at its peak, %d%% of %s.", sizeOf(need), pct(need, v.Memory.Size), sizeOf(v.Memory.Size)))
	}
	if need := v.CPU.need(); need > busy*v.CPU.Size {
		add.CPU = int(math.Ceil(need/busy - v.CPU.Size))
		v.Reasons = append(v.Reasons, fmt.Sprintf("Processor: the cell needs %.1f cores at its peak, %d%% of %.0f.", need, pct(need, v.CPU.Size), v.CPU.Size))
	}
	if d := disk; d != nil && d.Size > 0 {
		soon := float64(d.Used) + diskSoon*float64(max(0, d.Growth))
		days := math.Inf(1)
		if d.Growth > 0 {
			days = (diskFull*float64(d.Size) - float64(d.Used)) / float64(d.Growth)
		}
		if float64(d.Used) > diskBusy*float64(d.Size) || days < diskSoon {
			add.Disk = upGiB(soon/diskBusy - float64(d.Size))
			why := fmt.Sprintf("Disks: %s of %s full", sizeOf(float64(d.Used)), sizeOf(float64(d.Size)))
			if d.Growth > 0 {
				why += fmt.Sprintf(", growing %s a day: past %d%% in %d days", sizeOf(float64(d.Growth)), int(diskFull*100), int(max(0, days)))
			}
			v.Reasons = append(v.Reasons, why+".")
		}
	}
	// If a joined machine failed, could the others take its apps? The
	// server's loss stops the cell anyway.
	for _, m := range machines {
		if m.Server || len(machines) < 2 {
			continue
		}
		var need, free float64
		for _, mem := range m.AppMem {
			need += mem
		}
		for _, o := range machines {
			if o.Name != m.Name {
				free += max(0, o.Memory-o.MemReq)
			}
		}
		if short := upGiB(need - free); short > 0 && (v.Spare == nil || short > v.Spare.Short) {
			v.Spare = &spare{Machine: m.Name, Apps: slices.Sorted(maps.Keys(m.AppMem)), Short: short}
		}
	}
	if v.Spare != nil {
		add.Memory = max(add.Memory, v.Spare.Short)
		v.Reasons = append(v.Reasons, fmt.Sprintf("If %s failed, %s would not fit on the other machines: %s of memory short.",
			v.Spare.Machine, andList(v.Spare.Apps), sizeOf(float64(v.Spare.Short))))
	}
	v.Enough = add == addition{}
	if v.Enough {
		v.Summary = fmt.Sprintf("Room enough: memory at %d%% at its peak, processor at %d%%", pct(v.Memory.need(), v.Memory.Size), pct(v.CPU.need(), v.CPU.Size))
		if d := disk; d != nil && d.Size > 0 {
			v.Summary += fmt.Sprintf(", disks %d%% full", pct(float64(d.Used), float64(d.Size)))
		}
		v.Summary += "."
		return v
	}
	v.Add = &add
	var what []string
	if add.Memory > 0 {
		what = append(what, sizeOf(float64(add.Memory))+" of memory")
	}
	if add.CPU > 0 {
		what = append(what, fmt.Sprintf("%d cores", add.CPU))
	}
	if add.Disk > 0 {
		what = append(what, sizeOf(float64(add.Disk))+" of disk")
	}
	v.Summary = "Add a machine with at least " + strings.Join(what, ", ") + ". " + v.Reasons[0]
	return v
}

// andList joins names as people do: "a, b and c".
func andList(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// upGiB rounds bytes up to whole GiB; nothing below zero.
func upGiB(b float64) int64 { return int64(math.Ceil(max(0, b)/(1<<30))) << 30 }

func pct(part, whole float64) int {
	if whole <= 0 {
		return 0
	}
	return int(math.Round(100 * part / whole))
}

// sizeOf says bytes for people, in GB as the console does (GiB).
func sizeOf(b float64) string {
	if g := b / (1 << 30); g < 10 {
		return strconv.FormatFloat(math.Round(g*10)/10, 'f', -1, 64) + " GB"
	}
	return fmt.Sprintf("%.0f GB", b/(1<<30))
}

func (s *Server) capacity(w http.ResponseWriter, r *http.Request, _ *Caller) error {
	ctx := r.Context()
	var nodes corev1.NodeList
	if err := s.Kube.List(ctx, &nodes); err != nil {
		return err
	}
	said, err := cell.ReadMachines(ctx, s.Kube)
	if err != nil {
		return err
	}
	pods, err := s.cellPods(ctx)
	if err != nil {
		return err
	}
	load := map[string]*machineLoad{}
	var machines []machineLoad
	for _, n := range nodes.Items {
		if !cell.NodeReady(&n) || said[n.Name].Leaving != "" {
			continue
		}
		machines = append(machines, machineLoad{Name: n.Name, Server: viewNode(&n).Role == "server",
			Memory: float64(n.Status.Allocatable.Memory().Value()), CPU: n.Status.Allocatable.Cpu().AsApproximateFloat64(), AppMem: map[string]float64{}})
	}
	for i := range machines {
		load[machines[i].Name] = &machines[i]
	}
	for _, p := range pods {
		m := load[p.Spec.NodeName]
		if m == nil {
			continue
		}
		mem := float64(requested(&p))
		for _, c := range p.Spec.Containers {
			m.CPUReq += c.Resources.Requests.Cpu().AsApproximateFloat64()
		}
		m.MemReq += mem
		if app, ok := strings.CutPrefix(p.Namespace, "app-"); ok {
			m.AppMem[app] += mem
		}
	}
	memPeak, cpuPeak := s.peaks(ctx)
	var disk *diskRoom
	if disks, ok := s.disks(ctx); ok {
		disk = &diskRoom{}
		for _, m := range machines {
			disk.Size += disks[m.Name].Size
			disk.Used += disks[m.Name].Size - disks[m.Name].Free
		}
		growth, err := cell.DiskGrowth(ctx, func(ctx context.Context, q string) ([]cell.Series, error) {
			return s.query(ctx, "/api/v1/query", url.Values{"query": {q}})
		})
		if err != nil {
			s.log().Warn("no disk growth from the metrics store", "error", err)
		}
		for _, m := range machines {
			disk.Growth += int64(max(0, growth[m.Name]))
		}
	}
	slices.SortFunc(machines, func(a, b machineLoad) int { return cmp.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, judge(machines, memPeak, cpuPeak, disk))
	return nil
}

// peaks are the most memory (bytes) and processor (cores) the machines
// used at once over the last 7 days; nil without the metrics store.
func (s *Server) peaks(ctx context.Context) (memory, cpu *float64) {
	v, err := s.current(ctx, func(map[string]string) string { return "" },
		`max_over_time(sum(node_memory_working_set_bytes)[7d:15m])`,
		`max_over_time(sum(rate(node_cpu_usage_seconds_total[5m]))[7d:15m])`)
	if err != nil {
		s.log().Warn("no peaks from the metrics store", "error", err)
		return nil, nil
	}
	if m, ok := v[0][""]; ok {
		memory = &m
	}
	if c, ok := v[1][""]; ok {
		cpu = &c
	}
	return memory, cpu
}
