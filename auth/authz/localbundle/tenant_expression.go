// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package localbundle

import (
	"fmt"
	"maps"

	"github.com/google/cel-go/cel"

	"github.com/dsx-ai-factory/nvke/auth/authz"
)

// compileTenantExpression checks mappings at bundle load, not per request.
func compileTenantExpression(expression string) (cel.Program, error) {
	env, err := cel.NewEnv(
		cel.Variable("claims", cel.MapType(cel.StringType, cel.DynType)),
		cel.ParserExpressionSizeLimit(4096),
		cel.ParserRecursionLimit(32),
	)
	if err != nil {
		return nil, fmt.Errorf("create CEL environment: %w", err)
	}
	ast, issues := env.Compile(expression)
	if issues.Err() != nil {
		return nil, fmt.Errorf("compile CEL: %w", issues.Err())
	}
	if !ast.OutputType().IsExactType(cel.StringType) && !ast.OutputType().IsExactType(cel.DynType) {
		return nil, fmt.Errorf("must return a string, got %s", ast.OutputType())
	}
	program, err := env.Program(ast, cel.CostLimit(1000))
	if err != nil {
		return nil, fmt.Errorf("create CEL program: %w", err)
	}
	return program, nil
}

// evaluateTenantExpression excludes caller-controlled claims just as the direct
// claim source does. Failed mappings refuse even global requests before Cedar.
func evaluateTenantExpression(program cel.Program, claims map[string]any) (string, bool) {
	claims = maps.Clone(claims)
	delete(claims, "aud")
	delete(claims, "nonce")
	value, _, err := program.Eval(map[string]any{"claims": claims})
	if err != nil {
		return "", false
	}
	tenant, ok := value.Value().(string)
	if !ok || authz.CheckTenantID(tenant) != nil {
		return "", false
	}
	return tenant, true
}
