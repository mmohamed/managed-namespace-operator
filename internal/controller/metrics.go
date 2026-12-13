/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Controller names used as metric labels and controller runtime names.
const (
	controllerManagedNamespace              = "managednamespace"
	controllerManagedNamespaceConfiguration = "managednamespaceconfiguration"
)

var (
	// reconcileTotal counts the total number of reconciliations per controller.
	reconcileTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "managednamespace_reconcile_total",
			Help: "Number of reconciliations performed by the operator, by controller.",
		}, []string{"controller"},
	)

	// reconcileErrors counts the reconciliations that returned an error.
	reconcileErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "managednamespace_reconcile_errors_total",
			Help: "Number of reconciliations that returned an error, by controller.",
		}, []string{"controller"},
	)

	// callbacksTotal counts the successful callback executions.
	callbacksTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "managednamespace_callbacks_total",
			Help: "Number of successful callback executions.",
		}, []string{"controller"},
	)

	// callbackErrorsTotal counts the failed callback executions.
	callbackErrorsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "managednamespace_callbacks_errors_total",
			Help: "Number of failed callback executions (retries exhausted), by controller.",
		}, []string{"controller"},
	)
)

func init() {
	metrics.Registry.MustRegister(
		reconcileTotal,
		reconcileErrors,
		callbacksTotal,
		callbackErrorsTotal,
	)
}
