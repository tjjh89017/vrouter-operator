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

package v1

// ResolveNamespace returns the ref's Namespace, falling back to defaultNS if empty.
func ResolveNamespace(ref NameRef, defaultNS string) string {
	if ref.Namespace != "" {
		return ref.Namespace
	}
	return defaultNS
}

// ConfigAppliesBefore reports whether VRouterConfig a comes before b in the
// order that picks the one VRouterConfig applied to a VRouterTarget: the
// older creationTimestamp first, then the namespace, then the name. The order
// is total, so every reader picks the same config from the same set.
func ConfigAppliesBefore(a, b *VRouterConfig) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	if a.Namespace != b.Namespace {
		return a.Namespace < b.Namespace
	}
	return a.Name < b.Name
}
