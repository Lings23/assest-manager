package taskcenter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"sync"
	"testing"
	"time"

	"asset-platform/internal/asset"
)

const workerCrashChildEnv = "TASKCENTER_IMPORT_CRASH_CHILD"

func TestImportWorkerCrashChild(t *testing.T) {
	endpoint := os.Getenv(workerCrashChildEnv)
	if endpoint == "" {
		t.Skip("helper for the import worker process kill integration test")
	}
	store, err := OpenStore(t.Context(), os.Getenv("TASKCENTER_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	broker, err := NewAMQPBroker(os.Getenv("TASKCENTER_AMQP_TEST_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close()
	broker.exchange = os.Getenv("TASKCENTER_IMPORT_CRASH_EXCHANGE")
	broker.queue = os.Getenv("TASKCENTER_IMPORT_CRASH_QUEUE")
	assets, err := NewHTTPAssetClient(endpoint, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	newIntegrationWorker(t, store, broker, assets, 1, time.Second).Run(t.Context())
	t.Fatal("worker child returned before it was killed")
}

func TestWorkerPostgresAMQPImportResumesAfterProcessKill(t *testing.T) {
	store, broker := workerIntegrationDependencies(t)
	dsn := os.Getenv("TASKCENTER_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("TASK_TEST_DATABASE_URL")
	}
	assets, err := asset.OpenStore(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer assets.Close()
	task := executionTestTask(t, store, "import")
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = store.pool.Exec(ctx, `DELETE FROM asset.asset_versions WHERE changed_by=$1`, task.RequestedBy)
		_, _ = store.pool.Exec(ctx, `DELETE FROM asset.responsible_department_assets WHERE owner_id=$1`, task.RequestedBy)
		_, _ = store.pool.Exec(ctx, `DELETE FROM asset.import_idempotency WHERE task_id=$1`, task.ID)
	})
	const source = "department_name\none\ntwo\nthree\nfour\nfive\nsix\n"
	if _, err = store.pool.Exec(t.Context(), `UPDATE task_report.tasks SET input=jsonb_build_object('csv',$2::text) WHERE id=$1`, task.ID, source); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Transition(t.Context(), task.ID, Pending, Running, 1, nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Transition(t.Context(), task.ID, Running, AwaitingConfirmation, 100, map[string]any{"error_count": 0}, ""); err != nil {
		t.Fatal(err)
	}
	confirmed, err := store.ConfirmAndEnqueue(t.Context(), task.ID, task.RequestedBy)
	if err != nil {
		t.Fatal(err)
	}
	firstEvent := workerRequestedEvent(t, store, confirmed)

	type batch struct {
		rows   []asset.ImportRow
		result asset.BatchResult
	}
	var mu sync.Mutex
	var batches []batch
	secondCommitted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/assets/batch-limits" {
			_ = json.NewEncoder(w).Encode(asset.BatchLimits{MaxRows: 2, MaxBodyBytes: 1 << 20})
			return
		}
		var req asset.ImportBatchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "invalid batch", http.StatusBadRequest)
			return
		}
		result, err := assets.CreateBatchFast(r.Context(), req.TaskID, "responsible-department", req.OwnerID, req.DepartmentID, req.Rows)
		if err != nil {
			t.Error(err)
			http.Error(w, "asset write failed", http.StatusInternalServerError)
			return
		}
		mu.Lock()
		batches = append(batches, batch{req.Rows, result})
		count := len(batches)
		mu.Unlock()
		if count == 2 {
			// The asset commit succeeded, but the worker must die before seeing the response.
			close(secondCommitted)
			<-r.Context().Done()
			return
		}
		_ = json.NewEncoder(w).Encode(result)
	}))
	defer server.Close()
	counts := func() [5]int {
		t.Helper()
		var staged, marked, keys, records, versions int
		if err := store.pool.QueryRow(t.Context(), `SELECT
		 (SELECT count(*) FROM task_report.import_rows WHERE task_id=$1),
		 (SELECT count(*) FROM task_report.import_rows WHERE task_id=$1 AND committed_at IS NOT NULL),
		 (SELECT count(*) FROM asset.import_idempotency WHERE task_id=$1),
		 (SELECT count(*) FROM asset.responsible_department_assets WHERE owner_id=$2),
		 (SELECT count(*) FROM asset.asset_versions WHERE changed_by=$2 AND action='import')`, task.ID, task.RequestedBy).
			Scan(&staged, &marked, &keys, &records, &versions); err != nil {
			t.Fatal(err)
		}
		return [5]int{staged, marked, keys, records, versions}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestImportWorkerCrashChild$", "-test.timeout=25s", "-test.v")
	child.Env = append(os.Environ(), workerCrashChildEnv+"="+server.URL,
		"TASKCENTER_TEST_DATABASE_URL="+dsn,
		"TASKCENTER_IMPORT_CRASH_EXCHANGE="+broker.exchange,
		"TASKCENTER_IMPORT_CRASH_QUEUE="+broker.queue)
	var output bytes.Buffer
	child.Stdout, child.Stderr = &output, &output
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	childDone := make(chan struct{})
	var childErr error
	go func() {
		childErr = child.Wait()
		close(childDone)
	}()
	defer func() {
		_ = child.Process.Kill()
		<-childDone
	}()
	if err = broker.Publish(ctx, firstEvent); err != nil {
		t.Fatal(err)
	}
	select {
	case <-secondCommitted:
	case <-childDone:
		t.Fatalf("worker exited before the second asset commit: %v\n%s", childErr, output.String())
	case <-ctx.Done():
		t.Fatal("worker did not reach the second asset commit")
	}
	if got := counts(); got != [5]int{6, 2, 4, 4, 4} {
		t.Fatalf("at kill, staged/marked/keys/assets/versions=%v", got)
	}
	if err = child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-childDone:
		var exitErr *exec.ExitError
		if !errors.As(childErr, &exitErr) {
			t.Fatalf("worker was not abruptly killed: %v\n%s", childErr, output.String())
		}
	case <-ctx.Done():
		t.Fatal("killed worker did not exit")
	}
	crashed, err := store.WorkerTask(ctx, task.ID)
	if err != nil || crashed.State != Running || crashed.Attempt != 1 || crashed.DispatchVersion != confirmed.DispatchVersion ||
		crashed.WorkerID == "" || crashed.LeaseUntil == nil || !crashed.LeaseUntil.After(crashed.ObservedAt) {
		t.Fatalf("killed worker did not leave a live execution lease: %+v err=%v", crashed, err)
	}

	client, err := NewHTTPAssetClient(server.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	received := &workerFaultBroker{broker: broker}
	replacement := newIntegrationWorker(t, store, received, client, 1, time.Second)
	if replacement.workerID == crashed.WorkerID {
		t.Fatal("replacement reused the killed worker's identity")
	}
	intake, stop := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); replacement.Run(intake) }()
	defer func() {
		stop()
		select {
		case <-workerDone:
		case <-time.After(5 * time.Second):
			t.Error("replacement worker did not stop")
		}
	}()
	var recovered Task
	waitWorkerIntegration(t, 12*time.Second, func() bool {
		current, err := store.WorkerTask(ctx, task.ID)
		if err == nil && current.State == Failed && current.Attempt == 1 && current.DispatchVersion == confirmed.DispatchVersion+1 &&
			current.LastError == "execution lease expired" && !current.ObservedAt.Before(*crashed.LeaseUntil) &&
			current.NextRunAt != nil && !current.NextRunAt.After(current.ObservedAt) {
			recovered = current
			return true
		}
		return false
	})
	retry := workerRequestedEvent(t, store, recovered)
	if err = broker.Publish(ctx, retry); err != nil {
		t.Fatal(err)
	}
	waitWorkerIntegration(t, 5*time.Second, func() bool { return received.acknowledged.Load() == 2 })
	if received.redeliveries.Load() != 1 {
		t.Fatalf("original unacknowledged delivery was not returned by RabbitMQ: %d redeliveries", received.redeliveries.Load())
	}
	done, err := store.WorkerTask(ctx, task.ID)
	if err != nil || done.State != Succeeded || done.Attempt != 2 || done.DispatchVersion != recovered.DispatchVersion ||
		done.Result["created"] != float64(2) || done.Result["skipped"] != float64(4) || done.Result["committed"] != float64(6) {
		t.Fatalf("resumed task=%+v err=%v", done, err)
	}
	if got := counts(); got != [5]int{6, 6, 6, 6, 6} {
		t.Fatalf("after recovery, staged/marked/keys/assets/versions=%v", got)
	}
	rows := func(number int, names ...string) []asset.ImportRow {
		var result []asset.ImportRow
		for i, name := range names {
			result = append(result, asset.ImportRow{Key: fmt.Sprintf("%s:%d", task.ID, number+i), Fields: map[string]any{"department_name": name}})
		}
		return result
	}
	want := []batch{
		{rows(2, "one", "two"), asset.BatchResult{Created: 2}},
		{rows(4, "three", "four"), asset.BatchResult{Created: 2}},
		{rows(4, "three", "four"), asset.BatchResult{Skipped: 2}},
		{rows(6, "five", "six"), asset.BatchResult{Created: 2}},
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(batches, want) {
		t.Fatalf("actual asset requests and results: %+v\nwant: %+v", batches, want)
	}
}
