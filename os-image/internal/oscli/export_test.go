// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli

// PublishCommandWith builds the publish verb on the given dependencies, for
// the tests to substitute fakes.
var PublishCommandWith = publishCommand

// RenderCommandWith builds the render verb on the given runner.
var RenderCommandWith = renderCommand
