//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	docker "github.com/moby/moby/client"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcminio "github.com/testcontainers/testcontainers-go/modules/minio"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcrabbitmq "github.com/testcontainers/testcontainers-go/modules/rabbitmq"

	"github.com/magicelemental11/gophprofile/internal/broker/rabbitmq"
	"github.com/magicelemental11/gophprofile/internal/config"
	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/repository/postgres"
	"github.com/magicelemental11/gophprofile/internal/storage/s3"
)

func TestWorkerSIGTERMRequeuesBlockedAndPrefetchedMessages(t *testing.T) {
	ctx := t.Context()
	binary := filepath.Join(t.TempDir(), "worker")
	build, err := exec.CommandContext(ctx, "go", "build", "-o", binary, ".").CombinedOutput()
	require.NoError(t, err, "%s", build)

	pg, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, pg)
	require.NoError(t, err)
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable", "application_name=worker-shutdown-test")
	require.NoError(t, err)
	rabbit, err := tcrabbitmq.Run(ctx, "rabbitmq:4-management-alpine")
	testcontainers.CleanupContainer(t, rabbit)
	require.NoError(t, err)
	amqpURL, err := rabbit.AmqpURL(ctx)
	require.NoError(t, err)
	obj, err := tcminio.Run(ctx, "pgsty/minio:RELEASE.2026-08-04T00-00-00Z", tcminio.WithUsername("gopher"), tcminio.WithPassword("gopher-secret"))
	testcontainers.CleanupContainer(t, obj)
	require.NoError(t, err)
	endpoint, err := obj.ConnectionString(ctx)
	require.NoError(t, err)

	repo, err := postgres.New(ctx, dsn)
	require.NoError(t, err)
	require.NoError(t, repo.Migrate(ctx))
	repo.Close()
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	locker, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = locker.Close(context.Background()) })
	store, err := s3.New(ctx, config.S3{Endpoint: endpoint, AccessKey: "gopher", SecretKey: "gopher-secret", Bucket: "avatars"}, nil)
	require.NoError(t, err)
	broker, err := rabbitmq.Dial(amqpURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = broker.Close() })
	raw, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	queue, err := raw.Channel()
	require.NoError(t, err)

	var imageBytes bytes.Buffer
	require.NoError(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 16, 16))))
	var deliveries []struct{ avatarID, messageID string }
	for range 2 {
		id := uuid.NewString()
		s3Key := "originals/" + id + ".png"
		_, err := store.Put(ctx, s3Key, bytes.NewReader(imageBytes.Bytes()), int64(imageBytes.Len()), "image/png")
		require.NoError(t, err)
		_, err = conn.Exec(ctx, `INSERT INTO avatars (id,user_id,file_name,mime_type,size_bytes,s3_key,upload_status)
			VALUES ($1,'gopher','test.png','image/png',$2,$3,'uploaded')`, id, imageBytes.Len(), s3Key)
		require.NoError(t, err)
		payload, err := json.Marshal(domain.AvatarUploadEvent{AvatarID: id})
		require.NoError(t, err)
		message := uuid.NewString()
		require.NoError(t, broker.Publish(ctx, domain.Event{ID: message, RoutingKey: domain.RoutingUploaded, Payload: payload}))
		deliveries = append(deliveries, struct{ avatarID, messageID string }{id, message})
	}
	tx, err := locker.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT id FROM avatars WHERE id=$1 FOR UPDATE`, deliveries[0].avatarID)
	require.NoError(t, err)

	args := []string{"-d", dsn, "-amqp", amqpURL, "-s3-endpoint", endpoint, "-s3-access-key", "gopher", "-s3-secret-key", "gopher-secret", "-migrate-on-start=false", "-prefetch=10"}
	proc, exited, readyURL := startWorker(t, binary, args)
	require.Eventually(t, func() bool {
		var blocked bool
		err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name = 'worker-shutdown-test' AND wait_event_type = 'Lock' AND query LIKE 'UPDATE avatars%')`).Scan(&blocked)
		return err == nil && blocked
	}, 5*time.Second, 25*time.Millisecond, "worker never waited on the PostgreSQL row lock")

	dockerClient, err := testcontainers.NewDockerClientWithOpts(ctx)
	require.NoError(t, err)
	defer dockerClient.Close()
	_, err = dockerClient.ContainerPause(ctx, rabbit.GetContainerID(), docker.ContainerPauseOptions{})
	require.NoError(t, err)
	defer func() {
		_, _ = dockerClient.ContainerUnpause(context.Background(), rabbit.GetContainerID(), docker.ContainerUnpauseOptions{})
	}()
	stopWorker(t, proc, exited, func() {
		client := http.Client{Timeout: 200 * time.Millisecond}
		require.Eventually(t, func() bool {
			resp, err := client.Get(readyURL)
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			return err == nil && resp.StatusCode == http.StatusServiceUnavailable && bytes.Contains(body, []byte(`"status":"stopping"`))
		}, 3*time.Second, 25*time.Millisecond, "worker must report 503 while waiting to close the subscription")
		t.Log("readiness returned 503 (stopping) while RabbitMQ was paused")
		_, err := dockerClient.ContainerUnpause(ctx, rabbit.GetContainerID(), docker.ContainerUnpauseOptions{})
		require.NoError(t, err)
	})
	var pending int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM avatars WHERE processing_status='pending'`).Scan(&pending))
	require.Equal(t, 2, pending, "shutdown must not mark the blocked avatar failed or start the prefetched avatar")
	require.Eventually(t, func() bool {
		q, err := queue.QueueDeclarePassive(rabbitmq.QueueProcessing, true, false, false, false, nil)
		return err == nil && q.Messages == 2 && q.Consumers == 0
	}, 3*time.Second, 25*time.Millisecond, "both messages must be back in the queue before removing the lock")
	var returned []string
	for range 2 {
		d, ok, err := queue.Get(rabbitmq.QueueProcessing, false)
		require.NoError(t, err)
		require.True(t, ok)
		if d.MessageId == deliveries[0].messageID {
			require.True(t, d.Redelivered, "the active delivery must be requeued")
		}
		returned = append(returned, d.MessageId)
	}
	require.ElementsMatch(t, []string{deliveries[0].messageID, deliveries[1].messageID}, returned)
	require.NoError(t, queue.Nack(0, true, true))
	require.NoError(t, tx.Rollback(ctx))
	proc, exited, _ = startWorker(t, binary, args)
	require.Eventually(t, func() bool {
		var complete, processed int
		err := conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM avatars WHERE processing_status='completed'), (SELECT count(*) FROM processed_messages)`).Scan(&complete, &processed)
		return err == nil && complete == 2 && processed == 2
	}, 8*time.Second, 25*time.Millisecond)
	stopWorker(t, proc, exited, nil)
	for _, name := range []string{rabbitmq.QueueDead, rabbitmq.QueueProcessing} {
		q, err := queue.QueueDeclarePassive(name, true, false, false, false, nil)
		require.NoError(t, err)
		require.Zero(t, q.Messages, name)
	}
	t.Log("both deliveries requeued before releasing the lock, then processed and acknowledged after restart; DLQ empty")
}

func startWorker(t *testing.T, binary string, args []string) (*os.Process, <-chan error, string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	cmd := exec.Command(binary, append(append([]string(nil), args...), "-metrics-address", addr)...)
	log, err := os.Create(filepath.Join(t.TempDir(), "worker.log"))
	require.NoError(t, err)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Env = []string{"LOG_LEVEL=info"}
	require.NoError(t, cmd.Start())
	require.NoError(t, log.Close())
	done := make(chan struct{})
	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
		data, _ := os.ReadFile(log.Name())
		t.Logf("worker logs:\n%s", data)
	})
	client := http.Client{Timeout: 200 * time.Millisecond}
	readyURL := "http://" + addr + "/readyz"
	require.Eventually(t, func() bool {
		resp, err := client.Get(readyURL)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 25*time.Millisecond, "worker never became ready")
	return cmd.Process, exited, readyURL
}

func stopWorker(t *testing.T, proc *os.Process, exited <-chan error, duringDrain func()) {
	t.Helper()
	start := time.Now()
	require.NoError(t, proc.Signal(syscall.SIGTERM))
	if duringDrain != nil {
		duringDrain()
	}
	select {
	case err := <-exited:
		t.Logf("PID %d exited after SIGTERM in %s (status %v)", proc.Pid, time.Since(start), err)
		require.NoError(t, err)
	case <-time.After(time.Until(start.Add(8 * time.Second))):
		t.Fatal("worker did not exit after SIGTERM with the database still blocked")
	}
}
