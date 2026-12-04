// Copyright (c) 2026 Kata Contributors
//
// SPDX-License-Identifier: Apache-2.0

package directvolume

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"kata-containers/csi-kata-directvolume/pkg/utils"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DefaultKataRuntimeRoot is runtime-rs's sandbox directory. The Go runtime uses /run/vc/sbs.
const DefaultKataRuntimeRoot = "/run/kata"

const (
	volumeStatsTimeout   = 15 * time.Second
	maxStatsResponseSize = 1 << 20
)

func validateStatsConfig(cfg Config) error {
	u, err := url.Parse(cfg.RuntimeEndpoint)
	if err != nil || u.Scheme != "unix" || u.Host != "" || !filepath.IsAbs(u.Path) {
		return errors.New("runtime-endpoint must be an absolute unix:/// socket endpoint")
	}
	if !filepath.IsAbs(cfg.KataRuntimeRoot) {
		return errors.New("kata-runtime-root must be an absolute directory")
	}
	return nil
}

func (dv *directVolume) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if req.GetVolumeId() == "" || !filepath.IsAbs(req.GetVolumePath()) ||
		(req.GetStagingTargetPath() != "" && !filepath.IsAbs(req.GetStagingTargetPath())) {
		return nil, status.Error(codes.InvalidArgument, "volume ID and absolute volume path are required")
	}
	if dv.cri == nil {
		return nil, status.Error(codes.Unimplemented, "volume statistics require runtime-endpoint")
	}
	path, err := dv.statsPublishedPath(req)
	if err != nil {
		return nil, err
	}
	info, err := utils.GetMountInfo(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, status.Errorf(codes.NotFound, "volume metadata: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "volume metadata: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, volumeStatsTimeout)
	defer cancel()
	return dv.volumeStats(ctx, info)
}

// Staging happens on the host, so stats for a staging path still need a
// published target to identify the guest. Never guess between multiple targets.
func (dv *directVolume) statsPublishedPath(req *csi.NodeGetVolumeStatsRequest) (string, error) {
	if _, err := os.Stat(req.GetVolumePath()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", status.Errorf(codes.NotFound, "volume path: %v", err)
		}
		return "", status.Errorf(codes.Internal, "volume path: %v", err)
	}
	dv.mutex.Lock()
	defer dv.mutex.Unlock()
	vol, err := dv.state.GetVolumeByID(req.GetVolumeId())
	if err != nil {
		return "", err
	}
	path := req.GetVolumePath()
	if !vol.Published.Has(path) {
		if !vol.Staged.Has(path) {
			return "", status.Error(codes.NotFound, "volume is not staged or published at the requested path")
		}
		var published string
		for _, target := range vol.Published {
			if published != "" && target != published {
				return "", status.Error(codes.FailedPrecondition, "staged volume has multiple publish targets; use a published path")
			}
			published = target
		}
		if published == "" {
			return "", status.Error(codes.FailedPrecondition, "staged volume has no published guest filesystem")
		}
		path = published
	}
	return path, nil
}

func (dv *directVolume) volumeStats(ctx context.Context, info utils.MountInfo) (*csi.NodeGetVolumeStatsResponse, error) {
	if info.Device == "" {
		return nil, status.Error(codes.FailedPrecondition, "DAV metadata has no backing device")
	}
	id, err := sandboxIDForPod(ctx, dv.cri, info.Metadata[podUIDKey])
	if err != nil {
		return nil, err
	}
	// Sandbox IDs come from CRI, but must remain a single path component.
	if id == "." || id == ".." || filepath.Base(id) != id {
		return nil, status.Error(codes.Internal, "CRI returned an invalid sandbox ID")
	}
	socket := filepath.Join(dv.config.KataRuntimeRoot, id, "shim-monitor.sock")
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	client := &http.Client{Transport: transport}
	requestURL := "http://shim/direct-volume/stats?" + url.Values{"path": {info.Device}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "build shim stats request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Errorf(codes.Unavailable, "sandbox %q stats: %v", id, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatsResponseSize+1))
	if ctx.Err() != nil {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if err != nil || len(body) > maxStatsResponseSize {
		return nil, status.Error(codes.Internal, "could not read bounded shim stats response")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, status.Errorf(codes.Internal, "sandbox %q stats HTTP %d: %s", id, resp.StatusCode, body)
	}
	var stats csi.NodeGetVolumeStatsResponse
	if err := json.Unmarshal(body, &stats); err != nil {
		return nil, status.Errorf(codes.Internal, "decode shim stats: %v", err)
	}
	if len(stats.Usage) == 0 {
		return nil, status.Error(codes.Internal, "shim returned no filesystem usage")
	}
	for _, usage := range stats.Usage {
		if usage == nil || usage.Total < 0 || usage.Available < 0 || usage.Used < 0 ||
			(usage.Unit != csi.VolumeUsage_BYTES && usage.Unit != csi.VolumeUsage_INODES) {
			return nil, status.Error(codes.Internal, "shim returned invalid filesystem usage")
		}
	}
	return &stats, nil
}
