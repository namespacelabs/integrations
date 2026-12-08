package provider

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// enumMap maps Terraform string values to proto enum values.
type enumMap[T comparable] struct {
	values map[string]T
}

func newEnumMap[T comparable](values map[string]T) enumMap[T] {
	return enumMap[T]{values: values}
}

// Names returns the valid Terraform values, sorted.
func (m enumMap[T]) Names() []string {
	var names []string
	for k := range m.values {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func (m enumMap[T]) ToProto(v types.String) T {
	return m.values[v.ValueString()]
}

// FromProto returns the Terraform value for v, or null if v has no name
// (for example an unspecified enum value).
func (m enumMap[T]) FromProto(v T) types.String {
	for k, x := range m.values {
		if x == v {
			return types.StringValue(k)
		}
	}
	return types.StringNull()
}

// The helpers below convert server values to Terraform values. Proto3 cannot
// tell an unset field from its zero value, so a zero value from the server
// becomes null, unless the prior value (from state or plan) was that zero
// value. This keeps both `x = ""` and an omitted x stable across refreshes.

func stringFrom(v string, prior types.String) types.String {
	if v == "" && prior.IsNull() {
		return types.StringNull()
	}
	return types.StringValue(v)
}

func int64From[I ~int32 | ~int64](v I, prior types.Int64) types.Int64 {
	if v == 0 && prior.IsNull() {
		return types.Int64Null()
	}
	return types.Int64Value(int64(v))
}

func boolFrom(v bool, prior types.Bool) types.Bool {
	if !v && prior.IsNull() {
		return types.BoolNull()
	}
	return types.BoolValue(v)
}

// stringsFrom converts a server list. An empty server list stays empty if
// the prior value was an empty list, and becomes null otherwise.
func stringsFrom(v []string, prior []types.String) []types.String {
	if len(v) == 0 {
		if prior != nil {
			return []types.String{}
		}
		return nil
	}
	out := make([]types.String, 0, len(v))
	for _, s := range v {
		out = append(out, types.StringValue(s))
	}
	return out
}

func stringsTo(v []types.String) []string {
	if len(v) == 0 {
		return nil
	}
	out := make([]string, 0, len(v))
	for _, s := range v {
		out = append(out, s.ValueString())
	}
	return out
}

// setFrom converts a server list into a Terraform set, with the same null
// handling as stringsFrom.
func setFrom(ctx context.Context, v []string, prior types.Set, diags *diag.Diagnostics) types.Set {
	if len(v) == 0 && (prior.IsNull() || prior.IsUnknown()) {
		return types.SetNull(types.StringType)
	}
	v = slices.Clone(v)
	slices.Sort(v)
	v = slices.Compact(v)
	s, d := types.SetValueFrom(ctx, types.StringType, v)
	diags.Append(d...)
	return s
}

func setTo(ctx context.Context, v types.Set, diags *diag.Diagnostics) []string {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	var out []string
	diags.Append(v.ElementsAs(ctx, &out, false)...)
	slices.Sort(out)
	return out
}

func isNotFound(err error) bool {
	return status.Code(err) == codes.NotFound
}

// apiError renders an API error for a diagnostic.
func apiError(err error) string {
	if st, ok := status.FromError(err); ok {
		return fmt.Sprintf("%s (%s)", st.Message(), st.Code())
	}
	return err.Error()
}

func isFailedPrecondition(err error) bool {
	return status.Code(err) == codes.FailedPrecondition
}
