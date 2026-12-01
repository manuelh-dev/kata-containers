// Copyright (c) NVIDIA Corporation
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	kwhlog "github.com/slok/kubewebhook/v2/pkg/log"
)

const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// initDataSource names the ConfigMap whose data key of the same name holds the
// content of an init-data entry.
type initDataSource struct {
	key       string
	mode      injectionMode
	configMap string
	// optional sources produce no entry while their ConfigMap is absent.
	optional bool
}

// buildInitDataEntries returns the entries for sources, reading ConfigMaps
// through get.
func buildInitDataEntries(sources []initDataSource, get func(name string) (*corev1.ConfigMap, bool)) ([]initDataEntry, error) {
	entries := []initDataEntry{}
	for _, source := range sources {
		configMap, ok := get(source.configMap)
		if !ok {
			if source.optional {
				continue
			}
			return nil, fmt.Errorf("%s: ConfigMap %s not found", source.key, source.configMap)
		}
		content := configMap.Data[source.key]
		if strings.TrimSpace(content) == "" {
			return nil, fmt.Errorf("%s: ConfigMap %s has no content for it", source.key, source.configMap)
		}
		if strings.HasSuffix(source.key, ".json") && !json.Valid([]byte(content)) {
			return nil, fmt.Errorf("%s: ConfigMap %s does not contain valid JSON", source.key, source.configMap)
		}
		entries = append(entries, initDataEntry{key: source.key, mode: source.mode, content: content})
	}
	return entries, nil
}

func describeInitDataEntries(entries []initDataEntry) string {
	if len(entries) == 0 {
		return "none"
	}
	descriptions := make([]string, 0, len(entries))
	for _, entry := range entries {
		descriptions = append(descriptions, fmt.Sprintf("%s (%s) sha256:%x",
			entry.key, entry.mode, sha256.Sum256([]byte(entry.content))))
	}
	return strings.Join(descriptions, ", ")
}

// watchInitDataEntries stores the entries for sources and keeps them in sync
// with their ConfigMaps in the webhook's namespace. It fails if the initial
// entries are invalid. Later invalid content is logged and the previous
// entries are kept, so that a bad edit does not change what Pods receive.
func watchInitDataEntries(ctx context.Context, logger kwhlog.Logger, sources []initDataSource, entries *atomic.Pointer[[]initDataEntry]) error {
	if len(sources) == 0 {
		entries.Store(&[]initDataEntry{})
		return nil
	}

	namespace, err := os.ReadFile(serviceAccountNamespaceFile)
	if err != nil {
		return fmt.Errorf("read webhook namespace: %w", err)
	}
	restConfig, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("load in-cluster configuration: %w", err)
	}
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}

	stores := make(map[string]cache.Store)
	var configMapInformers []cache.SharedIndexInformer
	for _, source := range sources {
		name := source.configMap
		// Watching each ConfigMap by name lets the Role restrict access to
		// these ConfigMaps with resourceNames.
		factory := informers.NewSharedInformerFactoryWithOptions(client, 0,
			informers.WithNamespace(string(namespace)),
			informers.WithTweakListOptions(func(options *metav1.ListOptions) {
				options.FieldSelector = fields.OneTermEqualSelector("metadata.name", name).String()
			}))
		informer := factory.Core().V1().ConfigMaps().Informer()
		stores[name] = informer.GetStore()
		configMapInformers = append(configMapInformers, informer)
		go informer.Run(ctx.Done())
	}
	for _, informer := range configMapInformers {
		if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
			return fmt.Errorf("sync ConfigMaps in namespace %s", namespace)
		}
	}

	get := func(name string) (*corev1.ConfigMap, bool) {
		obj, ok, err := stores[name].GetByKey(string(namespace) + "/" + name)
		if err != nil || !ok {
			return nil, false
		}
		configMap, ok := obj.(*corev1.ConfigMap)
		return configMap, ok
	}

	var mu sync.Mutex
	description := ""
	update := func() error {
		mu.Lock()
		defer mu.Unlock()
		built, err := buildInitDataEntries(sources, get)
		if err != nil {
			return err
		}
		if newDescription := describeInitDataEntries(built); newDescription != description {
			logger.Infof("init-data entries: %s", newDescription)
			description = newDescription
		}
		entries.Store(&built)
		return nil
	}
	if err := update(); err != nil {
		return err
	}

	reload := func() {
		if err := update(); err != nil {
			logger.Errorf("keeping the previous init-data entries: %s", err)
		}
	}
	handler := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { reload() },
		UpdateFunc: func(any, any) { reload() },
		DeleteFunc: func(any) { reload() },
	}
	for _, informer := range configMapInformers {
		if _, err := informer.AddEventHandler(handler); err != nil {
			return fmt.Errorf("watch ConfigMaps: %w", err)
		}
	}
	return nil
}
