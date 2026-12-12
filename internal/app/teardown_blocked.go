package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) recordTeardownBlocked(ctx context.Context, db *store.DB, project store.Project, task store.Task, cause error) error {
	collect := func() []taskProcessDetail {
		// Owned roots cover the Sandbox only while this Task still holds it.
		home, err := s.homePath()
		if err != nil {
			return nil
		}
		roots, err := taskOwnedProcessRoots(ctx, db, home, project, task)
		if err != nil {
			return nil
		}
		pids, err := processIDsInRoots(roots)
		if err != nil {
			return nil
		}
		return processDetails(pids)
	}
	processes := stableTaskProcesses(collect(), collect)
	if len(processes) == 0 {
		notices, err := db.Notices(ctx, project.ID, false)
		if err != nil {
			return err
		}
		ids := make([]string, 0)
		for _, notice := range notices {
			if notice.TaskID == task.ID && (notice.Kind == "teardown_blocked" || notice.Kind == "teardown_incomplete") {
				hasBlockerIdentity := notice.Kind == "teardown_blocked"
				if notice.Kind == "teardown_incomplete" {
					var data struct {
						BlockerPIDs []int `json:"blocker_pids"`
					}
					if err := json.Unmarshal([]byte(notice.DataJSON), &data); err != nil {
						return err
					}
					hasBlockerIdentity = len(data.BlockerPIDs) > 0
				}
				if hasBlockerIdentity {
					ids = append(ids, fmt.Sprint(notice.ID))
				}
			}
		}
		if len(ids) > 0 {
			if _, err := db.AckNotices(ctx, project.ID, ids); err != nil {
				return err
			}
		}
		if _, err := db.ExecContext(ctx, `UPDATE notices SET data_json=json_set(data_json,'$.cleared',true) WHERE project_id=? AND task_id=? AND (kind='teardown_blocked' OR (kind='teardown_incomplete' AND json_array_length(data_json,'$.blocker_pids')>0))`, project.ID, task.ID); err != nil {
			return err
		}
		return db.PersistProject(ctx, project.ID)
	}
	remedy := "Stop the listed processes or move their cwd and open files outside the Sandbox, then retry Teardown."
	summary := fmt.Sprintf("%s teardown blocked by residual processes: %s. Remedy: %s", taskDisplayName(task), describeTaskProcesses(processes), remedy)
	blockerPIDs := taskProcessDetailsPIDSet(processes)
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		return err
	}
	for _, notice := range notices {
		if notice.TaskID != task.ID || (notice.Kind != "teardown_blocked" && notice.Kind != "teardown_incomplete") {
			continue
		}
		var cleared bool
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(json_extract(data_json,'$.cleared'),false) FROM notices WHERE id=?`, notice.ID).Scan(&cleared); err != nil {
			return err
		}
		if cleared {
			continue
		}
		if notice.Kind == "teardown_blocked" {
			var previous struct {
				Processes []taskProcessDetail `json:"processes"`
			}
			if err := json.Unmarshal([]byte(notice.DataJSON), &previous); err != nil {
				return err
			}
			if equalTaskProcessPIDs(blockerPIDs, taskProcessDetailsPIDSet(previous.Processes)) {
				return nil
			}
			continue
		}
		var previous struct {
			BlockerPIDs []int `json:"blocker_pids"`
		}
		if err := json.Unmarshal([]byte(notice.DataJSON), &previous); err != nil {
			return err
		}
		if equalTaskProcessPIDs(blockerPIDs, taskProcessPIDSet(previous.BlockerPIDs)) {
			return nil
		}
	}
	data, err := json.Marshal(map[string]any{"processes": processes, "blocker_pids": sortedTaskProcessPIDs(blockerPIDs), "error": cause.Error(), "remedy": remedy})
	if err != nil {
		return err
	}
	if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "teardown_blocked", Summary: summary, DataJSON: string(data)}); err != nil {
		return err
	}
	return nil
}

// transientProcessWindow separates the two scans behind stableTaskProcesses.
// It exceeds the lifetime of the `sleep 0.1` a polling loop spawns.
const transientProcessWindow = 200 * time.Millisecond

func sortedTaskProcessPIDs(pids map[int]bool) []int {
	result := make([]int, 0, len(pids))
	for pid := range pids {
		result = append(result, pid)
	}
	sort.Ints(result)
	return result
}

func equalTaskProcessPIDs(left, right map[int]bool) bool {
	if len(left) != len(right) {
		return false
	}
	for pid := range left {
		if !right[pid] {
			return false
		}
	}
	return true
}

func stableProcessIDs(first, next []int) []int {
	present := make(map[int]bool, len(next))
	for _, pid := range next {
		present[pid] = true
	}
	stable := make([]int, 0, len(first))
	for _, pid := range first {
		if present[pid] {
			stable = append(stable, pid)
		}
	}
	return stable
}

// stableTaskProcesses keeps the processes that survive a second scan. Short-lived
// children, such as the `sleep` a polling shell loop spawns each iteration,
// get a new PID on every scan and would otherwise make the blocking set differ
// between retries.
func stableTaskProcesses(first []taskProcessDetail, rescan func() []taskProcessDetail) []taskProcessDetail {
	if len(first) == 0 {
		return nil
	}
	time.Sleep(transientProcessWindow)
	still := make(map[int]bool)
	for _, process := range rescan() {
		still[process.PID] = true
	}
	stable := make([]taskProcessDetail, 0, len(first))
	for _, process := range first {
		if still[process.PID] {
			stable = append(stable, process)
		}
	}
	return stable
}

func describeTaskProcesses(processes []taskProcessDetail) string {
	labels := make([]string, 0, len(processes))
	for _, process := range processes {
		command := strings.TrimSpace(process.Command)
		if command == "" {
			command = "unknown command"
		}
		label := fmt.Sprintf("PID %d %s", process.PID, command)
		if len(process.Ports) > 0 {
			ports := make([]string, len(process.Ports))
			for index, port := range process.Ports {
				ports[index] = fmt.Sprintf("%d", port)
			}
			label += " (listening ports " + strings.Join(ports, ",") + ")"
		}
		labels = append(labels, label)
	}
	return strings.Join(labels, "; ")
}

func mergeTaskProcessDetails(groups ...[]taskProcessDetail) []taskProcessDetail {
	byPID := map[int]taskProcessDetail{}
	for _, group := range groups {
		for _, process := range group {
			if process.PID < 2 {
				continue
			}
			if old, found := byPID[process.PID]; found {
				if process.Command == "" {
					process.Command = old.Command
				}
				if len(process.Ports) == 0 {
					process.Ports = old.Ports
				}
			}
			byPID[process.PID] = process
		}
	}
	result := make([]taskProcessDetail, 0, len(byPID))
	for _, process := range byPID {
		result = append(result, process)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].PID < result[j].PID })
	return result
}

type taskProcessDetail struct {
	PID     int    `json:"pid"`
	Command string `json:"command"`
	Ports   []int  `json:"ports,omitempty"`
}

func taskProcessPIDSet(pids []int) map[int]bool {
	result := make(map[int]bool, len(pids))
	for _, pid := range pids {
		if pid > 1 {
			result[pid] = true
		}
	}
	return result
}

func taskProcessDetailsPIDSet(processes []taskProcessDetail) map[int]bool {
	pids := make([]int, 0, len(processes))
	for _, process := range processes {
		pids = append(pids, process.PID)
	}
	return taskProcessPIDSet(pids)
}

func processDetails(pids []int) []taskProcessDetail {
	result := make([]taskProcessDetail, 0, len(pids))
	for _, pid := range pids {
		command, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
		cmd := strings.Join(strings.Fields(strings.ReplaceAll(string(command), "\x00", " ")), " ")
		if cmd == "" {
			if comm, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm")); err == nil {
				cmd = strings.TrimSpace(string(comm))
			}
		}
		result = append(result, taskProcessDetail{PID: pid, Command: cmd, Ports: processListeningPorts(pid)})
	}
	return result
}

func processListeningPorts(pid int) []int {
	fdEntries, err := os.ReadDir(filepath.Join("/proc", strconv.Itoa(pid), "fd"))
	if err != nil {
		return nil
	}
	inodes := map[string]bool{}
	for _, entry := range fdEntries {
		target, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "fd", entry.Name()))
		if err != nil || !strings.HasPrefix(target, "socket:[") || !strings.HasSuffix(target, "]") {
			continue
		}
		inodes[strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")] = true
	}
	ports := map[int]bool{}
	for _, table := range []string{"tcp", "tcp6"} {
		contents, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "net", table))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(contents), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != "0A" || !inodes[fields[9]] {
				continue
			}
			separator := strings.LastIndexByte(fields[1], ':')
			if separator < 0 {
				continue
			}
			port, err := strconv.ParseInt(fields[1][separator+1:], 16, 32)
			if err == nil && port > 0 {
				ports[int(port)] = true
			}
		}
	}
	result := make([]int, 0, len(ports))
	for port := range ports {
		result = append(result, port)
	}
	sort.Ints(result)
	return result
}

func sandboxTaskProcessDetails(path string) ([]taskProcessDetail, error) {
	pids, err := sandboxProcessIDs(path)
	if err != nil {
		return nil, err
	}
	return processDetails(pids), nil
}

func taskScratchProcessDetails(home string, project store.Project, task store.Task) ([]taskProcessDetail, error) {
	root, err := validatedTaskScratchRoot(home, project, task)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	pids, err := processIDsInRoots([]ownedProcessRoot{{path: root, includeOpenFiles: true, includeMappedFiles: true}})
	if err != nil {
		return nil, err
	}
	return processDetails(pids), nil
}
