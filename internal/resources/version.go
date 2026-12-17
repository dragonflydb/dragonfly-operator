/*
Copyright 2023 DragonflyDB authors.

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

package resources

const (
	Version = "v2.2.0"
)

// AuthSidecarVersion is the default auth sidecar image tag. Release builds set it
// to the operator release tag with
// -ldflags "-X github.com/dragonflydb/dragonfly-operator/internal/resources.AuthSidecarVersion=<tag>".
// Unversioned builds fall back to latest; set spec.authentication.ldap.image there.
var AuthSidecarVersion = "latest"
