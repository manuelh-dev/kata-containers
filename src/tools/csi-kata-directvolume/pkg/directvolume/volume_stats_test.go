// Copyright (c) 2026 Kata Contributors
//
// SPDX-License-Identifier: Apache-2.0

package directvolume

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kata-containers/csi-kata-directvolume/pkg/state"
	"kata-containers/csi-kata-directvolume/pkg/utils"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func statsTestDriver(t *testing.T) *directVolume {
	t.Helper()
	s, err := state.New(filepath.Join(t.TempDir(), "state.json"))
	require.NoError(t, err)
	// Unix socket paths have a small length limit, even when TMPDIR is long.
	socketRoot, err := os.MkdirTemp("/tmp", "dav-stats-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(socketRoot)) })
	return &directVolume{
		config: Config{KataRuntimeRoot: socketRoot},
		state:  s,
		cri: &fakeSandboxLister{items: []*runtimeapi.PodSandbox{{
			Id: "sandbox", Metadata: &runtimeapi.PodSandboxMetadata{Uid: "pod"},
			State: runtimeapi.PodSandboxState_SANDBOX_READY,
		}}},
	}
}

func serveStats(t *testing.T, root, id string, handler http.HandlerFunc) {
	t.Helper()
	dir := filepath.Join(root, id)
	require.NoError(t, os.MkdirAll(dir, 0700))
	l, err := net.Listen("unix", filepath.Join(dir, "shim-monitor.sock"))
	require.NoError(t, err)
	server := &http.Server{Handler: handler}
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	go func() { _ = server.Serve(l) }()
}

func TestVolumeStats(t *testing.T) {
	const body = `{"usage":[{"unit":1,"total":9007199254740993,"available":9007199254740992,"used":1},{"unit":2,"total":100,"available":98,"used":2}],"volume_condition":{"abnormal":false}}`
	info := utils.MountInfo{Device: "/disks/a+b&c.raw", Metadata: map[string]string{podUIDKey: "pod"}}
	dv := statsTestDriver(t)
	serveStats(t, dv.config.KataRuntimeRoot, "sandbox", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/direct-volume/stats" || r.URL.Query().Get("path") != info.Device {
			t.Errorf("unexpected shim request: %s %s", r.Method, r.URL)
		}
		_, _ = w.Write([]byte(body))
	})
	stats, err := dv.volumeStats(context.Background(), info)
	require.NoError(t, err)
	require.Len(t, stats.Usage, 2)
	require.Equal(t, int64(9007199254740993), stats.Usage[0].Total)
	require.Equal(t, csi.VolumeUsage_BYTES, stats.Usage[0].Unit)
	require.Equal(t, csi.VolumeUsage_INODES, stats.Usage[1].Unit)
	require.NotNil(t, stats.VolumeCondition)
	require.False(t, stats.VolumeCondition.Abnormal)

	// A new sandbox must receive subsequent requests, even for the same pod.
	serveStats(t, dv.config.KataRuntimeRoot, "replacement", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(csi.NodeGetVolumeStatsResponse{Usage: []*csi.VolumeUsage{{Unit: csi.VolumeUsage_BYTES, Total: 200}}})
	})
	dv.cri.(*fakeSandboxLister).items[0].Id = "replacement"
	stats, err = dv.volumeStats(context.Background(), info)
	require.NoError(t, err)
	require.Equal(t, int64(200), stats.Usage[0].Total)
}

func TestStatsErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		status int
	}{
		{"shim error", "agent denied VolumeStatsRequest", http.StatusInternalServerError},
		{"invalid JSON", "VolumeStatsResponse { usage: [] }", http.StatusOK},
		{"missing usage", `{}`, http.StatusOK},
		{"null usage", `{"usage":[null]}`, http.StatusOK},
		{"negative counter", `{"usage":[{"unit":1,"total":-1}]}`, http.StatusOK},
		{"unknown unit", `{"usage":[{"unit":0,"total":1}]}`, http.StatusOK},
		{"oversized", strings.Repeat("x", maxStatsResponseSize+1), http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dv := statsTestDriver(t)
			serveStats(t, dv.config.KataRuntimeRoot, "sandbox", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := dv.volumeStats(context.Background(), utils.MountInfo{Device: "/disk", Metadata: map[string]string{podUIDKey: "pod"}})
			require.Equal(t, codes.Internal, status.Code(err))
			if tc.status != http.StatusOK {
				require.ErrorContains(t, err, tc.body)
			}
		})
	}
	dv := statsTestDriver(t)
	_, err := dv.volumeStats(context.Background(), utils.MountInfo{Device: "/disk"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = dv.volumeStats(context.Background(), utils.MountInfo{})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = dv.volumeStats(context.Background(), utils.MountInfo{Device: "/disk", Metadata: map[string]string{podUIDKey: "pod"}})
	require.Equal(t, codes.Unavailable, status.Code(err))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = dv.volumeStats(ctx, utils.MountInfo{Device: "/disk", Metadata: map[string]string{podUIDKey: "pod"}})
	require.Equal(t, codes.Canceled, status.Code(err))
}

func TestStatsPaths(t *testing.T) {
	dv := statsTestDriver(t)
	root := t.TempDir()
	publish, stage, other := filepath.Join(root, "publish"), filepath.Join(root, "stage"), filepath.Join(root, "other")
	for _, dir := range []string{publish, stage, other} {
		require.NoError(t, os.Mkdir(dir, 0700))
	}
	for _, tc := range []struct {
		name      string
		path      string
		published state.Strings
		code      codes.Code
	}{
		{"published", publish, state.Strings{publish}, codes.OK},
		{"staged", stage, state.Strings{publish}, codes.OK},
		{"duplicate publish retry", stage, state.Strings{publish, publish}, codes.OK},
		{"not in use", stage, nil, codes.FailedPrecondition},
		{"ambiguous", stage, state.Strings{publish, other}, codes.FailedPrecondition},
		{"unrelated path", other, state.Strings{publish}, codes.NotFound},
		{"missing path", filepath.Join(root, "missing"), state.Strings{publish}, codes.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, dv.state.UpdateVolume(state.Volume{VolID: "volume", Published: tc.published, Staged: state.Strings{stage}}))
			path, err := dv.statsPublishedPath(&csi.NodeGetVolumeStatsRequest{VolumeId: "volume", VolumePath: tc.path})
			require.Equal(t, tc.code, status.Code(err))
			if tc.code == codes.OK {
				require.Equal(t, publish, path)
			}
		})
	}
}

func TestNodeStats(t *testing.T) {
	dv := statsTestDriver(t)
	for _, req := range []*csi.NodeGetVolumeStatsRequest{nil, {}, {VolumeId: "volume", VolumePath: "relative"}, {VolumePath: "/absolute"}, {VolumeId: "volume", VolumePath: "/absolute", StagingTargetPath: "relative"}} {
		_, err := dv.NodeGetVolumeStats(context.Background(), req)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	caps, err := dv.NodeGetCapabilities(context.Background(), &csi.NodeGetCapabilitiesRequest{})
	require.NoError(t, err)
	hasStats := func(caps *csi.NodeGetCapabilitiesResponse) bool {
		for _, cap := range caps.Capabilities {
			if cap.GetRpc().GetType() == csi.NodeServiceCapability_RPC_GET_VOLUME_STATS {
				return true
			}
		}
		return false
	}
	require.True(t, hasStats(caps))
	dv.cri = nil
	caps, err = dv.NodeGetCapabilities(context.Background(), &csi.NodeGetCapabilitiesRequest{})
	require.NoError(t, err)
	require.False(t, hasStats(caps))
	_, err = dv.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: "volume", VolumePath: "/absolute"})
	require.Equal(t, codes.Unimplemented, status.Code(err))
}

func TestStatsConfig(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		root     string
		valid    bool
	}{
		{"unix:///run/containerd/containerd.sock", "/run/kata", true},
		{"unix:///custom/cri.sock", "/run/vc/sbs", true},
		{"tcp://localhost:1234", "/run/kata", false},
		{"unix://relative.sock", "/run/kata", false},
		{"unix:///run/containerd/containerd.sock", "relative", false},
	} {
		err := validateStatsConfig(Config{RuntimeEndpoint: tc.endpoint, KataRuntimeRoot: tc.root})
		require.Equal(t, tc.valid, err == nil)
	}
}
