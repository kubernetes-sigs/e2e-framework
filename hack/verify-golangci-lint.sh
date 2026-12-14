#!/usr/bin/env bash

# Copyright 2021 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o errexit
set -o nounset
set -o pipefail

VERSION=v2.16.0
URL_BASE=https://raw.githubusercontent.com/golangci/golangci-lint
URL=$URL_BASE/$VERSION/install.sh
INSTALL_CHECKSUM=1022ddb4d87ed252350ed03fc9677e250a4ae95cc6bcd4658c2a20a8a23d390f


if [[ ! -f .golangci.yml ]]; then
    echo 'ERROR: missing .golangci.yml in repo root' >&2
    exit 1
fi

if [[ "$(golangci-lint version --short 2>/dev/null)" != "${VERSION#v}" ]]; then
    INSTALL_DIR=$(mktemp -d)
    trap 'rm -rf "${INSTALL_DIR}"' EXIT
    INSTALL_SCRIPT="${INSTALL_DIR}/install.sh"
    curl -fsSL "${URL}" -o "${INSTALL_SCRIPT}"
    if ! (cd "${INSTALL_DIR}" && printf '%s  install.sh\n' "${INSTALL_CHECKSUM}" | sha256sum -c -); then
        echo 'ERROR: install script sha256 checksum invalid' >&2
        exit 1
    fi
    sh "${INSTALL_SCRIPT}" -b "${INSTALL_DIR}" "${VERSION}"
    export PATH="${INSTALL_DIR}:${PATH}"
fi

golangci-lint version
golangci-lint linters
golangci-lint run "$@"
