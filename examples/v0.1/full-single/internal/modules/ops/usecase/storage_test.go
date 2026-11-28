package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"gorbital.dev/actor"
	"gorbital.dev/modules/storage"

	opsdomain "example.com/acme-api/internal/modules/ops/domain"
	opsusecase "example.com/acme-api/internal/modules/ops/usecase"
)

// pingFails is a store whose check fails with an error that names what an
// S3 SDK's errors name.
type pingFails struct{ storage.Store }

const driverError = "operation error S3: HeadBucket, https response error StatusCode: 403, RequestID: 7Q2X9, host secret-bucket.s3.eu-west-3.amazonaws.com, api error AccessDenied for AKIAEXAMPLEKEYID"

func (pingFails) Info() storage.Info { return storage.Info{Driver: "s3"} }
func (pingFails) Ping(context.Context) error {
	return fmt.Errorf("%w: %s", storage.ErrUnavailable, driverError)
}

// TestStorageStatusHidesTheDriverError: GET /ops/storage reports a failed
// check with a fixed description, and the driver's error, which can name
// hosts, request IDs and key IDs, goes to the log only (OPS-3).
func TestStorageStatusHidesTheDriverError(t *testing.T) {
	var log bytes.Buffer
	svc := opsusecase.NewService(opsusecase.Deps{Storage: pingFails{}, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	viewer := actor.With(context.Background(), actor.Actor{Kind: actor.KindUser, ID: "usr_1", Permissions: []string{opsdomain.PermStorageRead}})

	st, err := svc.StorageStatus(viewer)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != "error" || st.Error != opsusecase.StorageUnreachable {
		t.Errorf("StorageStatus() = %q, %q; want error, %q", st.Status, st.Error, opsusecase.StorageUnreachable)
	}
	for _, leak := range []string{"secret-bucket", "7Q2X9", "AKIAEXAMPLEKEYID", "403"} {
		if strings.Contains(st.Error, leak) {
			t.Errorf("StorageStatus().Error = %q; carries %q from the driver", st.Error, leak)
		}
	}
	if !strings.Contains(log.String(), "storage check failed") || !strings.Contains(log.String(), "secret-bucket") {
		t.Errorf("log = %q; want the driver's error", log.String())
	}

	// Without a logger the error is discarded, not a panic.
	quiet := opsusecase.NewService(opsusecase.Deps{Storage: pingFails{}})
	if st, err := quiet.StorageStatus(viewer); err != nil || st.Error != opsusecase.StorageUnreachable {
		t.Errorf("StorageStatus() without a logger = %+v, %v", st, err)
	}
	if _, err := quiet.StorageStatus(context.Background()); !errors.Is(err, opsdomain.ErrUnauthenticated) {
		t.Errorf("StorageStatus() without an actor error = %v, want ErrUnauthenticated", err)
	}
}
