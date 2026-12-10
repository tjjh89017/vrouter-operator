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

package kubevirt

import (
	"context"
	"fmt"
	"time"

	"github.com/tjjh89017/vrouter-operator/internal/provider/qga"
)

// bootIDReadTimeout bounds the whole boot ID read, the guest-exec and the
// polls of its status, so a guest whose cat never exits cannot hold the
// reconcile.
const bootIDReadTimeout = 10 * time.Second

// BootID reads the guest boot ID and uptime with one guest-exec. The boot
// time is the operator time after the read minus the uptime, so it lies at
// most the duration of the read after the real boot.
func (p *Provider) BootID(ctx context.Context) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, bootIDReadTimeout)
	defer cancel()
	out, err := p.runGuestExecCapture(ctx, qga.CmdExecBootID)
	observedAt := time.Now()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read guest boot ID: %w", err)
	}
	id, uptime, err := qga.ParseBootID(out)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read guest boot ID: %w", err)
	}
	return id, observedAt.Add(-uptime), nil
}
