// Copyright (c) 2026 Kata Contributors
//
// SPDX-License-Identifier: Apache-2.0

package directvolume

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const podUIDKey = "csi.storage.k8s.io/pod.uid"

type sandboxLister interface {
	ListPodSandbox(context.Context, *runtimeapi.ListPodSandboxRequest, ...grpc.CallOption) (*runtimeapi.ListPodSandboxResponse, error)
}

func sandboxIDForPod(ctx context.Context, cri sandboxLister, uid string) (string, error) {
	if uid == "" {
		return "", status.Error(codes.FailedPrecondition, "DAV metadata has no Pod UID; podInfoOnMount is required")
	}

	// CRI has no Pod UID filter. Filter readiness on the server, then match the
	// standard metadata UID locally rather than relying on containerd labels.
	resp, err := cri.ListPodSandbox(ctx, &runtimeapi.ListPodSandboxRequest{
		Filter: &runtimeapi.PodSandboxFilter{
			State: &runtimeapi.PodSandboxStateValue{State: runtimeapi.PodSandboxState_SANDBOX_READY},
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return "", status.FromContextError(ctx.Err()).Err()
		}
		return "", status.Errorf(codes.Unavailable, "list sandboxes for pod %q: %v", uid, err)
	}
	var id string
	for _, sb := range resp.GetItems() {
		if sb.GetMetadata().GetUid() != uid || sb.GetState() != runtimeapi.PodSandboxState_SANDBOX_READY || sb.GetId() == "" {
			continue
		}
		if id != "" {
			return "", status.Errorf(codes.FailedPrecondition, "multiple ready sandboxes for pod %q", uid)
		}
		id = sb.GetId()
	}
	if id == "" {
		return "", status.Errorf(codes.Unavailable, "no ready sandbox for pod %q", uid)
	}
	return id, nil
}
