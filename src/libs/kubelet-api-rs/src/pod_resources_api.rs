// Copyright (c) 2026 Ant Group
// Copyright (c) 2026 NVIDIA Corporation
//
// SPDX-License-Identifier: Apache-2.0
//

//! Client for the kubelet PodResources API.

pub mod v1;

use anyhow::{anyhow, Context, Result};
use tokio::time::timeout;
use tonic::Request;

use crate::transport::{create_grpc_channel, MAX_RECV_MSG_SIZE};
use crate::KUBELET_API_TIMEOUT;
use v1::{
    pod_resources_lister_client::PodResourcesListerClient, GetPodResourcesRequest, PodResources,
};

/// Fetch kubelet resource assignments for a Pod by namespace and name.
pub async fn get_pod_resources(
    socket_path: &str,
    pod_namespace: &str,
    pod_name: &str,
) -> Result<PodResources> {
    let channel = create_grpc_channel(socket_path)
        .await
        .context("cold plug: failed to connect to kubelet")?;
    let mut client = PodResourcesListerClient::new(channel)
        .max_decoding_message_size(MAX_RECV_MSG_SIZE)
        .max_encoding_message_size(MAX_RECV_MSG_SIZE);
    let request = Request::new(GetPodResourcesRequest {
        pod_name: pod_name.to_owned(),
        pod_namespace: pod_namespace.to_owned(),
    });

    let response = timeout(KUBELET_API_TIMEOUT, client.get(request))
        .await
        .context("cold plug: GetPodResources timeout")?
        .context("cold plug: GetPodResources RPC failed")?;

    response
        .into_inner()
        .pod_resources
        .ok_or_else(|| anyhow!("cold plug: PodResources is nil"))
}
