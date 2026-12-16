// Copyright (c) 2026 NVIDIA Corporation
//
// SPDX-License-Identifier: Apache-2.0
//

//! Client for the kubelet Pods API.

use std::{collections::HashMap, fmt};

use anyhow::{ensure, Context, Result};
use prost::{bytes::Bytes, Message};
use tokio::time::timeout;
use tonic::{client::Grpc, codegen::http::uri::PathAndQuery, Request};
use tonic_prost::ProstCodec;

use crate::transport::{create_grpc_channel, MAX_RECV_MSG_SIZE};
use crate::KUBELET_API_TIMEOUT;

const GET_POD_METHOD: &str = "/v1alpha1.Pods/GetPod";
const HYPERVISOR_ANNOTATION_PREFIX: &str = "io.katacontainers.config.hypervisor.";

pub struct PodSnapshot {
    pub uid: String,
    pub hypervisor_annotations: Vec<(String, String)>,
    pub container_devices: Vec<ContainerDevices>,
}

impl fmt::Debug for PodSnapshot {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("PodSnapshot")
            .field("uid", &self.uid)
            .field(
                "hypervisor_annotation_count",
                &self.hypervisor_annotations.len(),
            )
            .field("container_device_count", &self.container_devices.len())
            .finish()
    }
}

#[derive(Debug, PartialEq, Eq)]
pub struct ContainerDevices {
    pub name: String,
    pub init_container: bool,
    pub allocations: Vec<DeviceAllocation>,
}

#[derive(Debug, PartialEq, Eq)]
pub struct DeviceAllocation {
    pub resource_name: String,
    pub device_ids: Vec<String>,
}

// staging/src/k8s.io/kubelet/pkg/apis/pods/v1alpha1/api.proto
#[derive(Clone, PartialEq, Message)]
struct GetPodRequest {
    #[prost(string, tag = "1")]
    pod_uid: String,
}

#[derive(Clone, PartialEq, Message)]
struct GetPodResponse {
    #[prost(bytes = "bytes", tag = "1")]
    pod: Bytes,
}

// GetPod returns a marshaled core/v1 Pod. Project only the fields needed by
// the shim, using the protobuf tags from the Kubernetes core/v1 and meta/v1 APIs.
#[derive(Clone, PartialEq, Message)]
struct Pod {
    #[prost(message, optional, tag = "1")]
    metadata: Option<PodMetadata>,
    #[prost(message, optional, tag = "3")]
    status: Option<PodStatus>,
}

#[derive(Clone, PartialEq, Message)]
struct PodMetadata {
    #[prost(string, tag = "5")]
    uid: String,
    #[prost(map = "string, string", tag = "12")]
    annotations: HashMap<String, String>,
}

#[derive(Clone, PartialEq, Message)]
struct PodStatus {
    #[prost(message, repeated, tag = "8")]
    containers: Vec<ContainerStatus>,
    #[prost(message, repeated, tag = "10")]
    init_containers: Vec<ContainerStatus>,
}

#[derive(Clone, PartialEq, Message)]
struct ContainerStatus {
    #[prost(string, tag = "1")]
    name: String,
    #[prost(message, repeated, tag = "14")]
    allocated_resources_status: Vec<ResourceStatus>,
}

#[derive(Clone, PartialEq, Message)]
struct ResourceStatus {
    #[prost(string, tag = "1")]
    name: String,
    #[prost(message, repeated, tag = "2")]
    resources: Vec<ResourceHealth>,
}

#[derive(Clone, PartialEq, Message)]
struct ResourceHealth {
    #[prost(string, tag = "1")]
    resource_id: String,
}

impl PodSnapshot {
    fn decode(pod_uid: &str, payload: Bytes) -> Result<Self> {
        let pod = Pod::decode(payload).context("decode GetPod response")?;
        let metadata = pod
            .metadata
            .context("GetPod response is missing Pod metadata")?;
        ensure!(
            metadata.uid == pod_uid,
            "GetPod returned a different Pod UID"
        );

        let hypervisor_annotations = metadata
            .annotations
            .into_iter()
            .filter(|(key, _)| key.starts_with(HYPERVISOR_ANNOTATION_PREFIX))
            .collect();

        let status = pod.status.unwrap_or_default();
        let container_devices = status
            .containers
            .into_iter()
            .map(|status| (status, false))
            .chain(
                status
                    .init_containers
                    .into_iter()
                    .map(|status| (status, true)),
            )
            .filter_map(|(status, init_container)| {
                let allocations: Vec<_> = status
                    .allocated_resources_status
                    .into_iter()
                    .filter(|resource| !resource.resources.is_empty())
                    .map(|resource| DeviceAllocation {
                        resource_name: resource.name,
                        device_ids: resource
                            .resources
                            .into_iter()
                            .map(|r| r.resource_id)
                            .collect(),
                    })
                    .collect();
                if allocations.is_empty() {
                    return None;
                }
                Some(ContainerDevices {
                    name: status.name,
                    init_container,
                    allocations,
                })
            })
            .collect();

        Ok(Self {
            uid: metadata.uid,
            hypervisor_annotations,
            container_devices,
        })
    }
}

/// Fetch the Pod by Kubernetes UID over the kubelet's Pods API socket.
/// Device assignments are reported only when present in the returned Pod status.
pub async fn get_pod_snapshot(socket_path: &str, pod_uid: &str) -> Result<PodSnapshot> {
    ensure!(!pod_uid.is_empty(), "GetPod requires a Kubernetes Pod UID");
    timeout(KUBELET_API_TIMEOUT, async {
        let channel = create_grpc_channel(socket_path)
            .await
            .context("connect to kubelet Pods API")?;
        let mut client = Grpc::new(channel).max_decoding_message_size(MAX_RECV_MSG_SIZE);
        client
            .ready()
            .await
            .context("Pods API client is not ready")?;
        let request = Request::new(GetPodRequest {
            pod_uid: pod_uid.to_owned(),
        });
        let response: tonic::Response<GetPodResponse> = client
            .unary(
                request,
                PathAndQuery::from_static(GET_POD_METHOD),
                ProstCodec::default(),
            )
            .await
            .context("GetPod RPC failed")?;
        PodSnapshot::decode(pod_uid, response.into_inner().pod)
    })
    .await
    .context("GetPod timed out")?
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn snapshot_keeps_hypervisor_annotations_and_reported_allocations() {
        let initdata_key = format!("{HYPERVISOR_ANNOTATION_PREFIX}cc_init_data");
        let allocation = ResourceStatus {
            name: "nvidia.com/gpu".into(),
            resources: vec![ResourceHealth {
                resource_id: "0".into(),
            }],
        };
        let pod = Pod {
            metadata: Some(PodMetadata {
                uid: "test-pod".into(),
                annotations: HashMap::from([
                    ("example.com/unrelated".into(), "discard".into()),
                    (initdata_key.clone(), "init-data".into()),
                ]),
            }),
            status: Some(PodStatus {
                init_containers: vec![ContainerStatus {
                    name: "init".into(),
                    allocated_resources_status: vec![allocation.clone()],
                }],
                containers: vec![
                    ContainerStatus {
                        name: "gpu".into(),
                        allocated_resources_status: vec![allocation],
                    },
                    ContainerStatus {
                        name: "cpu".into(),
                        allocated_resources_status: vec![],
                    },
                ],
            }),
        };

        let snapshot = PodSnapshot::decode("test-pod", pod.encode_to_vec().into()).unwrap();
        assert_eq!(snapshot.uid, "test-pod");
        assert_eq!(
            snapshot.hypervisor_annotations,
            [(initdata_key, "init-data".into())]
        );
        assert_eq!(
            snapshot.container_devices,
            [
                ContainerDevices {
                    name: "gpu".into(),
                    init_container: false,
                    allocations: vec![DeviceAllocation {
                        resource_name: "nvidia.com/gpu".into(),
                        device_ids: vec!["0".into()],
                    }],
                },
                ContainerDevices {
                    name: "init".into(),
                    init_container: true,
                    allocations: vec![DeviceAllocation {
                        resource_name: "nvidia.com/gpu".into(),
                        device_ids: vec!["0".into()],
                    }],
                },
            ]
        );
        assert!(!format!("{snapshot:?}").contains("init-data"));
    }

    #[test]
    fn snapshot_validates_uid_without_requiring_status() {
        let pod = Pod {
            metadata: Some(PodMetadata {
                uid: "test-pod".into(),
                annotations: HashMap::new(),
            }),
            status: None,
        };
        let payload: Bytes = pod.encode_to_vec().into();
        assert!(PodSnapshot::decode("other-pod", payload.clone()).is_err());
        let snapshot = PodSnapshot::decode("test-pod", payload).unwrap();
        assert!(snapshot.container_devices.is_empty());
    }
}
