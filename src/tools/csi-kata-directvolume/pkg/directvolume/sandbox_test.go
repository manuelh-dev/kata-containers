// Copyright (c) 2026 Kata Contributors
//
// SPDX-License-Identifier: Apache-2.0

package directvolume

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type fakeSandboxLister struct {
	items []*runtimeapi.PodSandbox
	err   error
}

func (f *fakeSandboxLister) ListPodSandbox(_ context.Context, req *runtimeapi.ListPodSandboxRequest, _ ...grpc.CallOption) (*runtimeapi.ListPodSandboxResponse, error) {
	if req.GetFilter().GetState() == nil || req.Filter.State.State != runtimeapi.PodSandboxState_SANDBOX_READY {
		return nil, errors.New("missing ready-state filter")
	}
	return &runtimeapi.ListPodSandboxResponse{Items: f.items}, f.err
}

func TestSandboxIDForPod(t *testing.T) {
	sb := func(id, uid string, ready bool) *runtimeapi.PodSandbox {
		state := runtimeapi.PodSandboxState_SANDBOX_NOTREADY
		if ready {
			state = runtimeapi.PodSandboxState_SANDBOX_READY
		}
		return &runtimeapi.PodSandbox{Id: id, Metadata: &runtimeapi.PodSandboxMetadata{Uid: uid}, State: state}
	}
	for _, tc := range []struct {
		name  string
		items []*runtimeapi.PodSandbox
		err   error
		code  codes.Code
		id    string
	}{
		{name: "ready match without labels", items: []*runtimeapi.PodSandbox{sb("other", "other-pod", true), sb("old", "pod", false), sb("current", "pod", true)}, code: codes.OK, id: "current"},
		{name: "no sandbox yet", code: codes.Unavailable},
		{name: "only stale sandbox", items: []*runtimeapi.PodSandbox{sb("old", "pod", false)}, code: codes.Unavailable},
		{name: "ambiguous", items: []*runtimeapi.PodSandbox{sb("a", "pod", true), sb("b", "pod", true)}, code: codes.FailedPrecondition},
		{name: "CRI unavailable", err: errors.New("offline"), code: codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cri := &fakeSandboxLister{items: tc.items, err: tc.err}
			id, err := sandboxIDForPod(context.Background(), cri, "pod")
			require.Equal(t, tc.code, status.Code(err))
			require.Equal(t, tc.id, id)
			_, err = sandboxIDForPod(context.Background(), nil, "")
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
		})
	}
}

func TestSandboxIDAfterReplacement(t *testing.T) {
	cri := &fakeSandboxLister{items: []*runtimeapi.PodSandbox{{Id: "old", Metadata: &runtimeapi.PodSandboxMetadata{Uid: "pod"}, State: runtimeapi.PodSandboxState_SANDBOX_READY}}}
	id, err := sandboxIDForPod(context.Background(), cri, "pod")
	require.NoError(t, err)
	require.Equal(t, "old", id)
	cri.items[0].Id = "replacement"
	id, err = sandboxIDForPod(context.Background(), cri, "pod")
	require.NoError(t, err)
	require.Equal(t, "replacement", id, "must query CRI again rather than cache the sandbox ID")
}
