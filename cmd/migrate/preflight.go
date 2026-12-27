package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	legacy "github.com/samuelncui/yatm/internal/migrate/legacy"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

type upgradeStatus struct {
	ProcessID     int     `json:"process_id"`
	RunningJobIDs []int64 `json:"running_job_ids"`
}

func preflight(ctx context.Context, db *gorm.DB, listen string, serviceStopped bool, servicePID int) error {
	// Identify the installed schema before selecting its running-state source.
	schema, err := installedSchema(db)
	if err != nil {
		return err
	}
	if serviceStopped || schema == legacy.SchemaEmpty {
		return nil
	}

	// legacy persists PROCESSING while a physical operation is active.
	if schema == legacy.SchemaLegacy {
		ids, err := legacy.RunningJobIDs(ctx, db)
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			return usertext.With(fmt.Errorf("running legacy Jobs must finish before upgrade, ids=%v", ids), "Jobs are running. Wait until they end, then start the upgrade again.")
		}
		return nil
	}

	// Observation must not close current admission before the operator consents.
	status, err := requestUpgradeStatus(ctx, listen, false, servicePID)
	if err != nil {
		return fmt.Errorf("inspect current service failed, %w", err)
	}
	if len(status.RunningJobIDs) > 0 {
		return usertext.With(fmt.Errorf("running current Jobs must finish before upgrade, ids=%v", status.RunningJobIDs), "Jobs are running. Wait until they end, then start the upgrade again.")
	}
	return nil
}

func quiesceService(ctx context.Context, listen string, servicePID int) ([]int64, error) {
	// Preflight already bound the endpoint to the systemd process and found no running Job.
	status, err := requestUpgradeStatus(ctx, listen, true, servicePID)
	if err != nil {
		return nil, err
	}
	return status.RunningJobIDs, nil
}

func requestUpgradeStatus(ctx context.Context, listen string, quiesce bool, servicePID int) (*upgradeStatus, error) {
	// Automatic service inspection must be bound to the process owned by systemd.
	if servicePID <= 0 {
		return nil, fmt.Errorf("service process identity is required")
	}
	status, err := requestUpgradeStatusResponse(ctx, listen, quiesce)
	if err != nil {
		return nil, err
	}
	if status.ProcessID != servicePID {
		return nil, usertext.With(fmt.Errorf("upgrade endpoint belongs to process %d, expected systemd process %d", status.ProcessID, servicePID), "Another process answers at the listen address. Check listen in config.yaml and the service name.")
	}
	return status, nil
}

func requestUpgradeStatusResponse(ctx context.Context, listen string, quiesce bool) (*upgradeStatus, error) {
	endpoint, err := upgradeStatusURL(listen)
	if err != nil {
		return nil, err
	}
	method := http.MethodGet
	if quiesce {
		method = http.MethodPost
		endpoint = strings.TrimSuffix(endpoint, "status") + "quiesce"
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create upgrade status request failed, %w", err)
	}
	response, err := (&http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}).Do(request)
	if err != nil {
		return nil, usertext.With(fmt.Errorf("request upgrade status failed, %w", err), "YATM does not answer at its listen address. Make sure that the service runs.")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusConflict {
		return nil, fmt.Errorf("upgrade status returned HTTP %d", response.StatusCode)
	}

	status := new(upgradeStatus)
	if err := json.NewDecoder(response.Body).Decode(status); err != nil {
		return nil, fmt.Errorf("decode upgrade status failed, %w", err)
	}
	return status, nil
}

func upgradeStatusURL(listen string) (string, error) {
	serverURL, err := localServerURL(listen)
	if err != nil {
		return "", err
	}
	return serverURL + "/files/_upgrade/status", nil
}

func localServerURL(listen string) (string, error) {
	// The service listens on a host:port address, never a URL.
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("parse service listen address failed, %w", err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return "", usertext.With(fmt.Errorf("upgrade requires a loopback or wildcard listen address"), "The upgrade can reach only a local service. Set listen to 127.0.0.1, or upgrade manually.")
		}
	}
	return (&url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(host, port),
	}).String(), nil
}
