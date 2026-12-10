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
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

// maxConcurrentReconciles is the worker count of each controller whose
// reconcile calls a provider endpoint (VRouterConfig, VRouterTarget,
// ProxmoxCluster). One slow or silent endpoint then holds one worker, not the
// whole controller. The workqueue never gives one object to two workers at
// the same time, so only reconciles of different objects run in parallel.
const maxConcurrentReconciles = 4

// providerControllerOptions returns the controller options for the
// controllers that call a provider endpoint.
func providerControllerOptions() controller.Options {
	return controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}
}
