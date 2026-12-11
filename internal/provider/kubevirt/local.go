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

import "time"

// LocalExecTimeout bounds each pod exec into a virt-launcher pod of the
// operator's own cluster. Each exec runs one short guest agent command; the
// longest is one guest-file-write of an apply script, a command of at most
// maxArgStrlen (128 KiB), which a working node writes in well under a
// second. Without
// a bound, an exec whose node or API server stops answering holds the
// reconcile worker until the connection breaks, with no upper limit. The
// value is the bound of a remote exec.
const LocalExecTimeout = 30 * time.Second
