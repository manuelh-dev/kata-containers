// Copyright (c) 2026 NVIDIA Corporation
//
// SPDX-License-Identifier: Apache-2.0
//

//! Clients for the kubelet's local gRPC APIs.

use std::time::Duration;

pub mod pod_resources_api;
pub mod pods_api;
mod transport;

/// Timeout for a kubelet gRPC request after connecting.
pub const KUBELET_API_TIMEOUT: Duration = Duration::from_secs(10);
