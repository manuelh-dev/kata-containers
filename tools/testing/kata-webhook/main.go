// Copyright (c) 2019 Intel Corporation
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sirupsen/logrus"
	kwhhttp "github.com/slok/kubewebhook/v2/pkg/http"
	kwhlogrus "github.com/slok/kubewebhook/v2/pkg/log/logrus"
	kwhmodel "github.com/slok/kubewebhook/v2/pkg/model"
	kwhmutating "github.com/slok/kubewebhook/v2/pkg/webhook/mutating"
)

const minMemoryLimitEnvKey = "MIN_MEMORY_LIMIT"

func getRuntimeClass(runtimeClassKey, defaultRuntimeClass string) string {
	if runtimeClass, ok := os.LookupEnv(runtimeClassKey); ok {
		return runtimeClass
	}
	return defaultRuntimeClass
}

func getMinMemoryLimit(minMemoryLimitKey string) (*resource.Quantity, error) {
	value, ok := os.LookupEnv(minMemoryLimitKey)
	if !ok {
		return nil, nil
	}

	minMemoryLimit, err := resource.ParseQuantity(value)
	if err != nil {
		return nil, fmt.Errorf("invalid %s %q: %w", minMemoryLimitKey, value, err)
	}
	if minMemoryLimit.Sign() <= 0 {
		return nil, fmt.Errorf("invalid %s %q: must be greater than zero", minMemoryLimitKey, value)
	}

	return &minMemoryLimit, nil
}

func enforceMinMemoryLimit(containers []corev1.Container, minimum resource.Quantity) {
	for i := range containers {
		currentMemoryLimit, ok := containers[i].Resources.Limits[corev1.ResourceMemory]
		if !ok || currentMemoryLimit.Cmp(minimum) >= 0 {
			continue
		}

		containers[i].Resources.Limits[corev1.ResourceMemory] = minimum
		fmt.Println("memory limit too low. Updating to: ", containers[i].Resources.Limits)
	}
}

func annotatePodMutator(_ context.Context, ar *kwhmodel.AdmissionReview, obj metav1.Object) (*kwhmutating.MutatorResult, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		// If not a pod just continue the mutation chain (if there is one) and don't do anything
		return &kwhmutating.MutatorResult{}, nil
	}

	// The Namespace is not always available in the pod Spec
	// specially when operators create the pods. Hence access
	// the Namespace in the actual request (vs the object)
	// https://godoc.org/k8s.io/api/admission/v1beta1#AdmissionRequest
	if whPolicy.nsBlacklist[ar.Namespace] {
		fmt.Println("blacklisted namespace: ", ar.Namespace)
		return &kwhmutating.MutatorResult{}, nil
	}
	// Check if we are only mutating pods in specific namespaces using the regular expression.
	if whPolicy.nsOnlyRegexp != nil && !whPolicy.nsOnlyRegexp.MatchString(ar.Namespace) {
		fmt.Println("namespace doesn't match re-only-namespaces: ", ar.Namespace)
		return &kwhmutating.MutatorResult{}, nil
	}

	// We cannot support --net=host in Kata
	// https://github.com/kata-containers/documentation/blob/master/Limitations.md#docker---nethost
	if pod.Spec.HostNetwork {
		fmt.Println("host network: ", pod.GetNamespace(), pod.GetName())
		return &kwhmutating.MutatorResult{}, nil
	}

	if pod.GetNamespace() == "sonobuoy" {
		fmt.Println("sonobuoy pods will not be changed to kata", pod.GetNamespace(), pod.GetName())
		return &kwhmutating.MutatorResult{}, nil
	}

	mutated := false
	runtimeClassEnvKey := "RUNTIME_CLASS"
	kataRuntimeClassName := getRuntimeClass(runtimeClassEnvKey, "kata")
	if pod.Spec.RuntimeClassName != nil {
		fmt.Println("explicit runtime: ", pod.GetNamespace(), pod.GetName(), pod.Spec.RuntimeClassName)
	} else {
		minMemoryLimit, err := getMinMemoryLimit(minMemoryLimitEnvKey)
		if err != nil {
			return nil, err
		}
		if minMemoryLimit != nil {
			enforceMinMemoryLimit(pod.Spec.Containers, *minMemoryLimit)
			enforceMinMemoryLimit(pod.Spec.InitContainers, *minMemoryLimit)
		}

		// Mutate the pod
		fmt.Println("setting runtime to kata: ", pod.GetNamespace(), pod.GetName())

		pod.Spec.RuntimeClassName = &kataRuntimeClassName
		mutated = true
	}

	if whPolicy.initDataRuntimeClasses[*pod.Spec.RuntimeClassName] {
		var entries []initDataEntry
		if loaded := whPolicy.initDataEntries.Load(); loaded != nil {
			entries = *loaded
		}
		initDataMutated, err := injectIntoInitData(pod, ar.Namespace, entries)
		if err != nil {
			return nil, fmt.Errorf("inject into init-data: %w", err)
		}
		if initDataMutated {
			fmt.Println("updated init-data: ", pod.GetNamespace(), pod.GetName())
			mutated = true
		}
	}

	if !mutated {
		return &kwhmutating.MutatorResult{}, nil
	}

	return &kwhmutating.MutatorResult{
		MutatedObject: pod,
	}, nil
}

type config struct {
	certFile                 string
	keyFile                  string
	nsBlacklist              string
	nsOnlyRegexp             string
	initDataRuntimeClasses   string
	agentPolicyMode          string
	agentPolicyConfigMap     string
	ociSettingsConfigMap     string
	clusterSettingsConfigMap string
}

type policy struct {
	nsBlacklist            map[string]bool
	nsOnlyRegexp           *regexp.Regexp
	initDataRuntimeClasses map[string]bool
	initDataEntries        atomic.Pointer[[]initDataEntry]
}

func parseRuntimeClasses(value string) (map[string]bool, error) {
	runtimeClasses := make(map[string]bool)
	if value == "" {
		return runtimeClasses, nil
	}
	for _, runtimeClass := range strings.Split(value, ",") {
		runtimeClass = strings.TrimSpace(runtimeClass)
		if runtimeClass == "" {
			return nil, fmt.Errorf("empty RuntimeClass name in %q", value)
		}
		runtimeClasses[runtimeClass] = true
	}
	return runtimeClasses, nil
}

var whPolicy *policy

func initFlags() *config {
	cfg := &config{}

	fl := flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	fl.StringVar(&cfg.certFile, "tls-cert-file", "", "TLS certificate file")
	fl.StringVar(&cfg.keyFile, "tls-key-file", "", "TLS key file")
	fl.StringVar(&cfg.nsBlacklist, "exclude-namespaces", "", "Comma separated namespace blacklist")
	fl.StringVar(&cfg.nsOnlyRegexp, "only-namespaces-regexp", "", "Regexp namespace filter applied after --exclude-namespaces")
	fl.StringVar(&cfg.initDataRuntimeClasses, "initdata-runtime-classes", "",
		"Comma separated RuntimeClass names whose Pods receive init-data injection")
	fl.StringVar(&cfg.agentPolicyMode, "agent-policy-mode", string(injectionPreserve),
		"How to handle policy.rego in init-data: preserve, set-if-absent, replace or fail-if-present")
	fl.StringVar(&cfg.agentPolicyConfigMap, "agent-policy-configmap", "",
		"ConfigMap in the webhook's namespace whose policy.rego key holds the Agent policy to inject into init-data")
	fl.StringVar(&cfg.ociSettingsConfigMap, "oci-settings-configmap", "",
		"ConfigMap in the webhook's namespace whose oci-settings.json key, if present, always replaces oci-settings.json in init-data")
	fl.StringVar(&cfg.clusterSettingsConfigMap, "cluster-settings-configmap", "",
		"ConfigMap in the webhook's namespace whose cluster-settings.json key, if present, always replaces cluster-settings.json in init-data")

	fl.Parse(os.Args[1:])
	return cfg
}

func main() {
	logrusLogEntry := logrus.NewEntry(logrus.New())
	logrusLogEntry.Logger.SetLevel(logrus.DebugLevel)
	logger := kwhlogrus.NewLogrus(logrusLogEntry)

	cfg := initFlags()

	whPolicy = &policy{}
	whPolicy.nsBlacklist = make(map[string]bool)
	if cfg.nsBlacklist != "" {
		for _, s := range strings.Split(cfg.nsBlacklist, ",") {
			whPolicy.nsBlacklist[s] = true
		}
	}

	if cfg.nsOnlyRegexp != "" {
		var err error
		whPolicy.nsOnlyRegexp, err = regexp.Compile(cfg.nsOnlyRegexp)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error compiling regular expression: %s", err)
			os.Exit(1)
		}
	}

	initDataRuntimeClasses, err := parseRuntimeClasses(cfg.initDataRuntimeClasses)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error parsing init-data RuntimeClasses: %s", err)
		os.Exit(1)
	}
	whPolicy.initDataRuntimeClasses = initDataRuntimeClasses

	policyMode, err := parseInjectionMode(cfg.agentPolicyMode)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error parsing Agent policy mode: %s", err)
		os.Exit(1)
	}
	var sources []initDataSource
	if policyMode != injectionPreserve {
		if cfg.agentPolicyConfigMap == "" {
			fmt.Fprintf(os.Stderr, "Agent policy mode %q requires -agent-policy-configmap", policyMode)
			os.Exit(1)
		}
		sources = append(sources, initDataSource{key: policyDataKey, mode: policyMode, configMap: cfg.agentPolicyConfigMap})
	}
	// Settings have no mode: while their ConfigMap exists, its content always
	// replaces the entry, because only the webhook may provide it.
	for _, source := range []struct{ key, configMap string }{
		{ociSettingsDataKey, cfg.ociSettingsConfigMap},
		{clusterSettingsDataKey, cfg.clusterSettingsConfigMap},
	} {
		if source.configMap != "" {
			sources = append(sources, initDataSource{
				key: source.key, mode: injectionReplace, configMap: source.configMap, optional: true,
			})
		}
	}
	if err := watchInitDataEntries(context.Background(), logger, sources, &whPolicy.initDataEntries); err != nil {
		fmt.Fprintf(os.Stderr, "error loading init-data entries: %s", err)
		os.Exit(1)
	}

	// Create our mutator
	mt := kwhmutating.MutatorFunc(annotatePodMutator)

	mcfg := kwhmutating.WebhookConfig{
		ID:      "podAnnotate",
		Obj:     &corev1.Pod{},
		Mutator: mt,
		Logger:  logger,
	}
	wh, err := kwhmutating.NewWebhook(mcfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error creating webhook: %s", err)
		os.Exit(1)
	}

	// Get the handler for our webhook.
	whHandler, err := kwhhttp.HandlerFor(kwhhttp.HandlerConfig{Webhook: wh, Logger: logger})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error creating webhook handler: %s", err)
		os.Exit(1)
	}

	port := ":8080"
	logger.Infof("Listening on %s", port)
	err = http.ListenAndServeTLS(port, cfg.certFile, cfg.keyFile, whHandler)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error serving webhook: %s", err)
		os.Exit(1)
	}
}
