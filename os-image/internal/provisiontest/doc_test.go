// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package provisiontest holds the container tests of the image build's
// scripts: provision.sh's signed-catalog and build-source blocks, boot-smoke's
// catalog and apt-source checks, and compose-image-inputs.py, each run against
// the real apt, reprepro and gpg of the containertest tool images. A block is
// read from its script between its BEGIN and END marker lines when the test
// runs, so the tests run the code the image build runs.
//
// The package has no code of its own. Its tests run only when
// NVKE_OS_CONTAINER_RUNTIME names a container runtime; see containertest.
package provisiontest
