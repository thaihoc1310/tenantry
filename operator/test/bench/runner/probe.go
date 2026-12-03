package main

import (
	"context"
	"encoding/csv"
	"fmt"
	"log"
	"os"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// probeOps is one cycle of the probe: 4 GETs, 4 LISTs and 2 writes (a
// ConfigMap created, then deleted).
var probeOps = []string{"get", "list", "create", "get", "list", "get", "list", "delete", "get", "list"}

const probeNamespace = "bench-probe"

// probe times one small apiserver call every 1/rate seconds until ctx ends,
// one CSV row per call. Each call starts at its scheduled time in its own
// goroutine, so a slow apiserver does not lower the rate.
func (r *runner) probe(ctx context.Context, cs kubernetes.Interface, rate float64, path string, done chan<- struct{}) {
	defer close(done)
	f, err := os.Create(path)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var mu sync.Mutex
	w := csv.NewWriter(f)
	_ = w.Write([]string{"unix_ms", "lag_ms", "op", "ms", "created", "ready", "error"})

	setup := context.Background()
	_, _ = cs.CoreV1().Namespaces().Create(setup, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: probeNamespace}}, metav1.CreateOptions{})
	_, _ = cs.CoreV1().ConfigMaps(probeNamespace).Create(setup, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "probe-get"}}, metav1.CreateOptions{})

	// Written ConfigMaps are named per run: a run stopped between a create
	// and its delete leaves one behind.
	run := strconv.FormatInt(time.Now().Unix(), 36)
	call := func(op string, cycle int) error {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cms := cs.CoreV1().ConfigMaps(probeNamespace)
		name := fmt.Sprintf("p-%s-%d", run, cycle)
		var err error
		switch op {
		case "get":
			_, err = cms.Get(c, "probe-get", metav1.GetOptions{})
		case "list":
			_, err = cs.CoreV1().ConfigMaps("kube-system").List(c, metav1.ListOptions{})
		case "create":
			_, err = cms.Create(c, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
		case "delete":
			err = cms.Delete(c, name, metav1.DeleteOptions{})
		}
		return err
	}

	every := time.Duration(float64(time.Second) / rate)
	flush := time.NewTicker(5 * time.Second)
	defer flush.Stop()
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := 0; ; i++ {
		at := t0.Add(time.Duration(i) * every)
		select {
		case <-ctx.Done():
			wg.Wait()
			mu.Lock()
			w.Flush()
			mu.Unlock()
			return
		case <-flush.C:
			mu.Lock()
			w.Flush()
			mu.Unlock()
			i-- // not a call
			continue
		case <-time.After(time.Until(at)):
		}
		wg.Add(1)
		go func(op string, cycle int, at time.Time) {
			defer wg.Done()
			created, ready := r.createdN.Load(), r.readyN.Load()
			start := time.Now()
			err := call(op, cycle)
			d := time.Since(start)
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			mu.Lock()
			_ = w.Write([]string{strconv.FormatInt(at.UnixMilli(), 10), msMicro(start.Sub(at)), op, msMicro(d),
				strconv.FormatInt(created, 10), strconv.FormatInt(ready, 10), msg})
			mu.Unlock()
		}(probeOps[i%len(probeOps)], i/len(probeOps), at)
	}
}

// msMicro is d in milliseconds with two decimals.
func msMicro(d time.Duration) string {
	return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 2, 64)
}
