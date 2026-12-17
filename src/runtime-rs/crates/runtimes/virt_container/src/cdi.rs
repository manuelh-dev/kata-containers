// Copyright (c) 2026 Ant Group
//
// SPDX-License-Identifier: Apache-2.0
//

use std::{collections::HashMap, sync::Arc};

use anyhow::{anyhow, Result};
use cdi::cache::{new_cache, with_auto_refresh, CdiOption};
use cdi::spec_dirs::with_spec_dirs;
use cdi::specs::config::DeviceNode;
use container_device_interface as cdi;
use kubelet_api_rs::{pod_resources_api::get_pod_resources, pods_api::PodSnapshot};
use serde::Deserialize;

/// DEFAULT_DYNAMIC_CDI_SPEC_PATH is the default directory for dynamic CDI Specs,
/// which can be overridden by specifying a different path when creating the cache.
const DEFAULT_DYNAMIC_CDI_SPEC_PATH: &str = "/var/run/cdi";
/// DEFAULT_STATIC_CDI_SPEC_PATH is the default directory for static CDI Specs,
/// which can be overridden by specifying a different path when creating the cache.
const DEFAULT_STATIC_CDI_SPEC_PATH: &str = "/etc/cdi";

/// Typed projection of the upstream `DeviceNode` fields we need. The upstream
/// struct keeps `path` / `host_path` as `pub(crate)`, so we round-trip through
/// serde with a fixed field-name contract rather than relying on JSON key strings.
#[derive(Deserialize)]
struct DeviceNodePaths {
    path: Option<String>,
    #[serde(rename = "hostPath")]
    host_path: Option<String>,
}

/// Returns the host-side path for a CDI `DeviceNode`: `hostPath` if present,
/// otherwise `path`.
pub(crate) fn device_node_host_path(dn: &DeviceNode) -> Option<String> {
    let v = serde_json::to_value(dn).ok()?;
    let paths: DeviceNodePaths = serde_json::from_value(v).ok()?;
    paths.host_path.or(paths.path)
}

pub(crate) async fn handle_cdi_devices(devices: &[String]) -> Result<Vec<DeviceNode>> {
    if devices.is_empty() {
        info!(slog_scope::logger(), "no pod CDI devices requested.");
        return Ok(vec![]);
    }
    // Explicitly set the cache options to disable auto-refresh and
    // to use the default spec dirs for dynamic and static CDI Specs
    let options: Vec<CdiOption> = vec![
        with_auto_refresh(false),
        with_spec_dirs(&[DEFAULT_DYNAMIC_CDI_SPEC_PATH, DEFAULT_STATIC_CDI_SPEC_PATH]),
    ];
    let cache: Arc<std::sync::Mutex<cdi::cache::Cache>> = new_cache(options);

    let target_devices = {
        let mut target_devices = vec![];
        // Lock cache within this scope, std::sync::Mutex has no Send
        // and await will not work with time::sleep
        let mut cache = cache.lock().unwrap();
        match cache.refresh() {
            Ok(_) => {}
            Err(e) => {
                return Err(anyhow!("Refreshing cache failed: {:?}", e));
            }
        }

        for dev in devices.iter() {
            info!(
                slog_scope::logger(),
                "Requested CDI device with FQN: {}", dev
            );
            match cache.get_device(dev) {
                Some(device) => {
                    info!(
                        slog_scope::logger(),
                        "Target CDI device: {}",
                        device.get_qualified_name()
                    );
                    if let Some(devnodes) = device.edits().container_edits.device_nodes {
                        target_devices.extend(devnodes.iter().cloned());
                    }
                }
                None => {
                    return Err(anyhow!(
                        "Failed to get device node for CDI device: {} in cache",
                        dev
                    ));
                }
            }
        }

        target_devices
    };
    info!(
        slog_scope::logger(),
        "target CDI devices to inject: {:?}", target_devices
    );

    Ok(target_devices)
}

// containerd CRI annotations
const SANDBOX_NAME_ANNOTATION: &str = "io.kubernetes.cri.sandbox-name";
const SANDBOX_NAMESPACE_ANNOTATION: &str = "io.kubernetes.cri.sandbox-namespace";

// CRI-O annotations (fallback)
const CRIO_NAME_ANNOTATION: &str = "io.kubernetes.cri-o.KubeName";
const CRIO_NAMESPACE_ANNOTATION: &str = "io.kubernetes.cri-o.Namespace";

pub(crate) async fn get_pod_cdi_devices(
    socket: &str,
    annotations: &HashMap<String, String>,
) -> Result<Vec<String>> {
    let pod_name = annotations
        .get(SANDBOX_NAME_ANNOTATION)
        .or_else(|| annotations.get(CRIO_NAME_ANNOTATION))
        .ok_or_else(|| {
            anyhow::anyhow!(
                "cold plug: missing annotation {} or {}",
                SANDBOX_NAME_ANNOTATION,
                CRIO_NAME_ANNOTATION
            )
        })?;

    let pod_namespace = annotations
        .get(SANDBOX_NAMESPACE_ANNOTATION)
        .or_else(|| annotations.get(CRIO_NAMESPACE_ANNOTATION))
        .ok_or_else(|| {
            anyhow::anyhow!(
                "cold plug: missing annotation {} or {}",
                SANDBOX_NAMESPACE_ANNOTATION,
                CRIO_NAMESPACE_ANNOTATION
            )
        })?;

    let pod_resources = get_pod_resources(socket, pod_namespace, pod_name).await?;

    let mut devices = Vec::new();
    for container in &pod_resources.containers {
        for device in &container.devices {
            devices.extend(cdi_device_names(&device.resource_name, &device.device_ids));
        }
    }

    Ok(devices)
}

pub(crate) fn snapshot_cdi_devices(snapshot: &PodSnapshot) -> Option<Vec<String>> {
    Some(
        snapshot
            .device_plugin_allocations()?
            .iter()
            .flat_map(|container| &container.allocations)
            .flat_map(|allocation| {
                cdi_device_names(&allocation.resource_name, &allocation.device_ids)
            })
            .collect(),
    )
}

fn cdi_device_names<'a>(
    resource_name: &'a str,
    device_ids: &'a [String],
) -> impl Iterator<Item = String> + 'a {
    device_ids
        .iter()
        .map(move |id| format!("{resource_name}={id}"))
}
