package main

import (
	"encoding/csv"
	"log"
	"os"
	"strconv"
	"sync"
	"time"
)

func ms(from, to time.Time) string {
	if from.IsZero() || to.IsZero() {
		return ""
	}
	return strconv.FormatInt(to.Sub(from).Milliseconds(), 10)
}

func unixMS(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return strconv.FormatInt(t.UnixMilli(), 10)
}

// writeItems writes items.csv, one row per tenant: times in ms from the
// intended create (from the intended delete for delete_*). Rewritten whole
// at every hold and at the end.
func (r *runner) writeItems(path string) {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		log.Print(err)
		return
	}
	w := csv.NewWriter(f)
	head := []string{"idx", "name", "mode", "intended_unix_ms", "send_lag_ms", "ack_ms", "ready_ms", "error"}
	switch r.mode {
	case "tenantry", "dedicated":
		for _, c := range wsConditions {
			head = append(head, c+"_ms")
		}
	case "capsule", "capsule-default":
		head = append(head, "tenant_ready_ms", "quota_ready_ms", "replication_ready_ms", "ns_retries")
	case "edgenet":
		for _, c := range edgeSteps {
			head = append(head, c+"_ms")
		}
	}
	head = append(head, "races", "delete_intended_unix_ms", "delete_send_lag_ms", "delete_ms", "delete_error")
	_ = w.Write(head)
	r.mu.Lock()
	for _, it := range r.ordered {
		row := []string{strconv.Itoa(it.idx), it.name, r.mode, unixMS(it.intended),
			ms(it.intended, it.sent), ms(it.intended, it.ack), ms(it.intended, it.ready), it.err}
		switch r.mode {
		case "tenantry", "dedicated":
			for _, c := range wsConditions {
				row = append(row, ms(it.intended, it.cond[c]))
			}
		case "capsule", "capsule-default":
			row = append(row, ms(it.intended, it.tenantReady), ms(it.intended, it.quotaReady), ms(it.intended, it.gtrReady), strconv.Itoa(it.nsRetries))
		case "edgenet":
			for _, c := range edgeSteps {
				row = append(row, ms(it.intended, it.cond[c]))
			}
		}
		row = append(row, strconv.Itoa(it.races), unixMS(it.delIntended), ms(it.delIntended, it.delSent), ms(it.delIntended, it.gone), it.delErr)
		_ = w.Write(row)
	}
	r.mu.Unlock()
	w.Flush()
	if err := w.Error(); err != nil {
		log.Print(err)
	}
	_ = f.Close()
	if err := os.Rename(tmp, path); err != nil {
		log.Print(err)
	}
}

// holdLog is holds.csv: one row per hold, unix ms on the runner clock. n is
// the number of tenants created; drained is when all of them were usable
// (or failed); end = drained + S. timed_out: the drain gave up.
type holdLog struct {
	mu sync.Mutex
	f  *os.File
	w  *csv.Writer
}

func openHolds(path string) (*holdLog, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	h := &holdLog{f: f, w: csv.NewWriter(f)}
	_ = h.w.Write([]string{"n", "t_hold_start_ms", "t_drained_ms", "t_end_ms", "timed_out"})
	h.w.Flush()
	return h, nil
}

func (h *holdLog) add(n int, start, drained, end time.Time, timedOut bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_ = h.w.Write([]string{strconv.Itoa(n), unixMS(start), unixMS(drained), unixMS(end), strconv.FormatBool(timedOut)})
	h.w.Flush()
}

func (h *holdLog) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.w.Flush()
	_ = h.f.Close()
}
