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

package types

import (
	"context"
	"time"
)

// BootIdentifier is an optional Provider interface for a provider that can
// read an identity of the current guest boot.
type BootIdentifier interface {
	// BootID returns an ID that changes on every boot of the guest and the
	// time that boot started, on the operator clock. An error means that the
	// guest did not answer; it says nothing about a reboot.
	BootID(ctx context.Context) (id string, bootTime time.Time, err error)
}
