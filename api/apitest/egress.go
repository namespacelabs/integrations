package apitest

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	networkv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/network/v1beta"
	"namespacelabs.dev/integrations/proto/namespace/stdlib"
)

// Limits enforced by the production egress policy service.
const (
	maxEgressPolicyTagLength          = 64
	maxEgressPolicyDescriptionLength  = 256
	maxEgressPolicyRulesPerPolicy     = 50
	maxEgressPolicyAdditionalRulesets = 10
	maxEgressPolicyDomainsPerRule     = 100
	maxEgressPolicyDomainLength       = 256
	maxEgressPolicyEndpointHeaders    = 100
	maxEgressPolicyStringFieldLength  = 4096
)

var (
	egressPolicyTagRegex = regexp.MustCompile(`^[a-z0-9-]+$`)
	allowlistDomainRegex = regexp.MustCompile(`^(\*\.)?[a-zA-Z0-9_-]{1,63}(\.[a-zA-Z0-9_-]{1,63})*\.?$`)
)

// EgressPolicyService is an in-memory fake of
// namespace.cloud.network.v1beta.EgressPolicyService.
type EgressPolicyService struct {
	networkv1beta.UnimplementedEgressPolicyServiceServer

	ws *workspace
}

type storedEgressPolicy struct {
	policy    *networkv1beta.EgressPolicy // as returned to clients
	revision  int64
	createdAt time.Time
}

func (s *EgressPolicyService) CreateEgressPolicy(ctx context.Context, req *networkv1beta.CreateEgressPolicyRequest) (*networkv1beta.CreateEgressPolicyResponse, error) {
	if err := validatePublicEgressPolicy(req.GetPolicy()); err != nil {
		return nil, err
	}

	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	if err := validateEgressPolicy(req.GetPolicy(), s.ws.knownRulesets); err != nil {
		return nil, err
	}

	tag := req.GetPolicy().GetTag()
	if s.ws.findEgress(tag) != nil {
		return nil, status.Errorf(codes.AlreadyExists, "egress policy %q already exists", tag)
	}

	if want := len(s.ws.egress) + 1; want > s.ws.cfg.MaxEgressPolicies {
		return nil, status.Errorf(codes.ResourceExhausted, "reached the maximum number of egress policies for a single tenant, want: %d limit: %d", want, s.ws.cfg.MaxEgressPolicies)
	}

	stored := &storedEgressPolicy{policy: storedEgressForm(req.GetPolicy()), revision: 1, createdAt: s.ws.now()}
	s.ws.egress = append(s.ws.egress, stored)

	return &networkv1beta.CreateEgressPolicyResponse{Revision: stored.revision}, nil
}

func (s *EgressPolicyService) UpdateEgressPolicy(ctx context.Context, req *networkv1beta.UpdateEgressPolicyRequest) (*networkv1beta.UpdateEgressPolicyResponse, error) {
	if err := validatePublicEgressPolicy(req.GetPolicy()); err != nil {
		return nil, err
	}

	if req.GetMatchRevision() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "policy revision must be positive")
	}

	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	if err := validateEgressPolicy(req.GetPolicy(), s.ws.knownRulesets); err != nil {
		return nil, err
	}

	tag := req.GetPolicy().GetTag()
	existing := s.ws.findEgress(tag)
	if existing == nil {
		return nil, s.ws.egressNotFound(tag)
	}

	if existing.revision != req.GetMatchRevision() {
		return nil, status.Error(codes.FailedPrecondition, "update does not match stored egress policy revision")
	}

	existing.policy = storedEgressForm(req.GetPolicy())
	existing.revision++

	return &networkv1beta.UpdateEgressPolicyResponse{Revision: existing.revision}, nil
}

func (s *EgressPolicyService) GetEgressPolicy(ctx context.Context, req *networkv1beta.GetEgressPolicyRequest) (*networkv1beta.GetEgressPolicyResponse, error) {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	existing := s.ws.findEgress(req.GetTag())
	if existing == nil {
		return nil, s.ws.egressNotFound(req.GetTag())
	}

	return &networkv1beta.GetEgressPolicyResponse{
		Policy:   proto.CloneOf(existing.policy),
		Revision: existing.revision,
	}, nil
}

// DeleteEgressPolicy removes a policy. Like production, it is a soft delete:
// workloads that still reference the tag are not checked, and later lookups
// or references of the tag report when it was deleted.
func (s *EgressPolicyService) DeleteEgressPolicy(ctx context.Context, req *networkv1beta.DeleteEgressPolicyRequest) (*networkv1beta.DeleteEgressPolicyResponse, error) {
	if req.GetTag() == "" {
		return nil, status.Error(codes.InvalidArgument, "tag is required")
	}

	if req.MatchRevision != nil && req.GetMatchRevision() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "policy revision must be positive")
	}

	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	if err := s.ws.deleteEgress(req.GetTag(), req.MatchRevision); err != nil {
		return nil, err
	}

	return &networkv1beta.DeleteEgressPolicyResponse{}, nil
}

func (s *EgressPolicyService) ListEgressPolicies(ctx context.Context, req *networkv1beta.ListEgressPoliciesRequest) (*networkv1beta.ListEgressPoliciesResponse, error) {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	resp := &networkv1beta.ListEgressPoliciesResponse{}
	for _, p := range s.ws.egress {
		resp.Policies = append(resp.Policies, &networkv1beta.ListEgressPoliciesResponse_EgressPolicyEntry{
			Policy:   proto.CloneOf(p.policy),
			Revision: p.revision,
		})
	}
	return resp, nil
}

// Put stores policy directly, bypassing validation, and returns its new
// revision. An existing policy with the same tag is replaced, and its
// revision is incremented.
func (s *EgressPolicyService) Put(policy *networkv1beta.EgressPolicy) int64 {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	if existing := s.ws.findEgress(policy.GetTag()); existing != nil {
		existing.policy = storedEgressForm(policy)
		existing.revision++
		return existing.revision
	}

	s.ws.egress = append(s.ws.egress, &storedEgressPolicy{policy: storedEgressForm(policy), revision: 1, createdAt: s.ws.now()})
	return 1
}

// Get returns a copy of the stored policy and its revision.
func (s *EgressPolicyService) Get(tag string) (*networkv1beta.EgressPolicy, int64, bool) {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	if existing := s.ws.findEgress(tag); existing != nil {
		return proto.CloneOf(existing.policy), existing.revision, true
	}
	return nil, 0, false
}

// List returns copies of all stored policies, in insertion order.
func (s *EgressPolicyService) List() []*networkv1beta.EgressPolicy {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	var out []*networkv1beta.EgressPolicy
	for _, p := range s.ws.egress {
		out = append(out, proto.CloneOf(p.policy))
	}
	return out
}

// Delete removes a policy unconditionally, the way DeleteEgressPolicy does
// without match_revision: references are not checked, and the deletion is
// recorded so later lookups and references report it.
func (s *EgressPolicyService) Delete(tag string) error {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()
	return s.ws.deleteEgress(tag, nil)
}

// Reset removes all policies and forgets past deletions, ignoring references.
func (s *EgressPolicyService) Reset() {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()
	s.ws.egress = nil
	s.ws.egressDeletedAt = nil
}

// deleteEgress requires w.mu to be held. matchRevision is only checked when set.
func (w *workspace) deleteEgress(tag string, matchRevision *int64) error {
	idx := slices.IndexFunc(w.egress, func(p *storedEgressPolicy) bool { return p.policy.GetTag() == tag })
	if idx < 0 {
		return w.egressNotFound(tag)
	}

	if matchRevision != nil && w.egress[idx].revision != *matchRevision {
		return status.Error(codes.FailedPrecondition, "delete does not match stored egress policy revision")
	}

	w.egress = slices.Delete(w.egress, idx, idx+1)
	if w.egressDeletedAt == nil {
		w.egressDeletedAt = map[string]time.Time{}
	}
	w.egressDeletedAt[tag] = w.now()
	return nil
}

// egressDeletedError reports when tag was last deleted, or returns nil if it
// never was. Callers only use it for tags they could not see, which, while a
// re-created policy propagates, includes tags that are live again.
func (w *workspace) egressDeletedError(tag string, code codes.Code) error {
	at, ok := w.egressDeletedAt[tag]
	if !ok {
		return nil
	}
	return status.Errorf(code, "egress policy %q was deleted at %s", tag, at.UTC().Format(time.RFC3339))
}

// egressNotFound is the error for a tag that is not live.
func (w *workspace) egressNotFound(tag string) error {
	if err := w.egressDeletedError(tag, codes.NotFound); err != nil {
		return err
	}
	return status.Errorf(codes.NotFound, "egress policy %q not found", tag)
}

func (w *workspace) findEgress(tag string) *storedEgressPolicy {
	for _, p := range w.egress {
		if p.policy.GetTag() == tag {
			return p
		}
	}
	return nil
}

// storedEgressForm returns the policy as production stores and returns it:
// unchanged, except that from_endpoint headers sent with a plain value are
// returned as value_from.static.
func storedEgressForm(p *networkv1beta.EgressPolicy) *networkv1beta.EgressPolicy {
	out := proto.CloneOf(p)
	for _, rule := range out.GetSpec().GetRules() {
		for _, h := range rule.GetInject().GetFromEndpoint().GetHeaders() {
			if h.GetValueFrom() == nil && h.GetValue() != "" {
				h.ValueFrom = &stdlib.ResolvableValue{Static: h.GetValue()}
			}
			h.Value = ""
		}
	}
	return out
}

// validatePublicEgressPolicy mirrors the checks the public API layer makes
// before handing the policy to the egress policy store.
func validatePublicEgressPolicy(p *networkv1beta.EgressPolicy) error {
	if len(p.GetSpec().GetAllowedEgressDomains()) > 0 { //nolint:staticcheck // deprecated field is rejected on purpose.
		return status.Error(codes.InvalidArgument, "allowed_egress_domains cannot be set on workspace egress policies; use ALLOW rules instead")
	}

	for i, rule := range p.GetSpec().GetRules() {
		for _, h := range rule.GetInject().GetFromEndpoint().GetHeaders() {
			if h.GetValueFrom() != nil && h.GetValue() != "" {
				return status.Errorf(codes.InvalidArgument, "egress policy rule #%d: inject.from_endpoint: header %q sets both value and value_from", i, h.GetName())
			}
		}
	}

	return nil
}

func invalidf(format string, args ...any) error {
	return status.Errorf(codes.InvalidArgument, format, args...)
}

// validateEgressPolicy mirrors the egress policy store's validation, in the same order.
func validateEgressPolicy(p *networkv1beta.EgressPolicy, knownRulesets map[string]struct{}) error {
	if p == nil || strings.TrimSpace(p.GetTag()) == "" {
		return invalidf("policy tag is required")
	}

	tag := p.GetTag()
	if len(tag) > maxEgressPolicyTagLength {
		return invalidf("policy tag is too long, max length allowed is %d", maxEgressPolicyTagLength)
	}

	if !egressPolicyTagRegex.MatchString(tag) {
		return invalidf("policy tag %q must match regex %q", tag, egressPolicyTagRegex.String())
	}

	if len(p.GetDescription()) > maxEgressPolicyDescriptionLength {
		return invalidf("policy %q: description is too long, max length allowed is %d", tag, maxEgressPolicyDescriptionLength)
	}

	spec := p.GetSpec()
	if len(spec.GetRules()) > maxEgressPolicyRulesPerPolicy {
		return invalidf("policy %q: too many rules, max allowed is %d", tag, maxEgressPolicyRulesPerPolicy)
	}

	if len(spec.GetAdditionalRulesets()) > maxEgressPolicyAdditionalRulesets {
		return invalidf("policy %q: too many additional_rulesets, max allowed is %d", tag, maxEgressPolicyAdditionalRulesets)
	}

	for _, rs := range spec.GetAdditionalRulesets() {
		if _, ok := knownRulesets[normalizeRulesetTag(rs)]; !ok {
			return invalidf("policy %q: unknown managed ruleset tag %q", tag, rs)
		}
	}

	switch spec.GetMode() {
	case networkv1beta.EgressPolicySpec_MODE_UNKNOWN:
		return invalidf("policy %q: mode must be set", tag)
	case networkv1beta.EgressPolicySpec_DISABLED, networkv1beta.EgressPolicySpec_ADVISORY, networkv1beta.EgressPolicySpec_BLOCK, networkv1beta.EgressPolicySpec_ALLOW_ALL:
	default:
		return invalidf("policy %q: invalid mode %d", tag, spec.GetMode())
	}

	dpi := spec.GetDeepPacketInspection()
	for i, r := range spec.GetRules() {
		domains := r.GetMatcher().GetMatchDomains()
		if len(domains) == 0 {
			return invalidf("policy %q rule #%d: must match at least one domain", tag, i)
		}

		if len(domains) > maxEgressPolicyDomainsPerRule {
			return invalidf("policy %q rule #%d: too many match_domains, max allowed is %d", tag, i, maxEgressPolicyDomainsPerRule)
		}

		// validateDomainAllowlist also limits the length, but the store
		// checks it first with its own error message.
		for _, d := range domains {
			if len(d) > maxEgressPolicyDomainLength {
				return invalidf("policy %q rule #%d: match domain too long, max length allowed is %d", tag, i, maxEgressPolicyDomainLength)
			}
		}

		if err := validateDomainAllowlist(domains); err != nil {
			return invalidf("policy %q rule #%d: %v", tag, i, err)
		}

		switch r.GetOp() {
		case networkv1beta.EgressPolicySpec_Rule_ALLOW:
			if r.GetProxy() != nil || r.GetInject() != nil {
				return invalidf("policy %q rule #%d: ALLOW rule must not set proxy or inject options", tag, i)
			}

		case networkv1beta.EgressPolicySpec_Rule_PROXY:
			if !dpi {
				return invalidf("policy %q rule #%d: PROXY rule requires deep_packet_inspection to be enabled", tag, i)
			}
			via := strings.TrimSpace(r.GetProxy().GetViaDomain())
			if via == "" {
				return invalidf("policy %q rule #%d: PROXY rule requires proxy.via_domain", tag, i)
			}
			if len(via) > maxEgressPolicyStringFieldLength {
				return invalidf("policy %q rule #%d: proxy.via_domain is too long, max length allowed is %d", tag, i, maxEgressPolicyStringFieldLength)
			}
			// Production validates the untrimmed value.
			if err := validateProxyTarget(r.GetProxy().GetViaDomain()); err != nil {
				return invalidf("policy %q rule #%d: %v", tag, i, err)
			}
			if r.GetAllow() != nil || r.GetInject() != nil {
				return invalidf("policy %q rule #%d: PROXY rule must not set allow or inject options", tag, i)
			}

		case networkv1beta.EgressPolicySpec_Rule_INJECT:
			if !dpi {
				return invalidf("policy %q rule #%d: INJECT rule requires deep_packet_inspection to be enabled", tag, i)
			}
			if err := validateInject(tag, i, r.GetInject()); err != nil {
				return err
			}
			if r.GetAllow() != nil || r.GetProxy() != nil {
				return invalidf("policy %q rule #%d: INJECT rule must not set allow or proxy options", tag, i)
			}

		default:
			return invalidf("policy %q rule #%d: op must be set", tag, i)
		}
	}

	return nil
}

func validateInject(tag string, i int, inject *networkv1beta.EgressPolicySpec_InjectOpts) error {
	if h := strings.TrimSpace(inject.GetHeaderName()); h == "" {
		return invalidf("policy %q rule #%d: INJECT rule requires inject.header_name", tag, i)
	} else if len(h) > maxEgressPolicyStringFieldLength {
		return invalidf("policy %q rule #%d: inject.header_name is too long, max length allowed is %d", tag, i, maxEgressPolicyStringFieldLength)
	}

	if !httpguts.ValidHeaderFieldName(inject.GetHeaderName()) {
		return invalidf("policy %q rule #%d: inject.header_name is invalid", tag, i)
	}

	secretID := inject.GetFromSecretId()
	value := inject.GetValue()
	endpoint := inject.GetFromEndpoint()

	sources := 0
	for _, set := range []bool{secretID != "", value != "", endpoint != nil} {
		if set {
			sources++
		}
	}
	if sources != 1 {
		return invalidf("policy %q rule #%d: exactly one of inject.from_secret_id, inject.value or inject.from_endpoint is required", tag, i)
	}

	if len(secretID) > maxEgressPolicyStringFieldLength {
		return invalidf("policy %q rule #%d: inject.from_secret_id is too long, max length allowed is %d", tag, i, maxEgressPolicyStringFieldLength)
	}
	if len(value) > maxEgressPolicyStringFieldLength {
		return invalidf("policy %q rule #%d: inject.value is too long, max length allowed is %d", tag, i, maxEgressPolicyStringFieldLength)
	}
	if secretID != "" && !isValidSecretID(secretID) {
		return invalidf("policy %q rule #%d: inject.from_secret_id is invalid", tag, i)
	}
	if !httpguts.ValidHeaderFieldValue(value) {
		return invalidf("policy %q rule #%d: inject.value contains invalid characters", tag, i)
	}

	if endpoint != nil {
		if endpoint.GetUrl() == "" {
			return invalidf("policy %q rule #%d: inject.from_endpoint.url is required", tag, i)
		}
		if len(endpoint.GetUrl()) > maxEgressPolicyStringFieldLength {
			return invalidf("policy %q rule #%d: inject.from_endpoint.url is too long, max length allowed is %d", tag, i, maxEgressPolicyStringFieldLength)
		}
		if err := validateEndpointURL(normalizeEndpointURL(endpoint.GetUrl())); err != nil {
			return invalidf("policy %q rule #%d: inject.from_endpoint.url is invalid", tag, i)
		}
		if len(endpoint.GetHeaders()) > maxEgressPolicyEndpointHeaders {
			return invalidf("policy %q rule #%d: inject.from_endpoint has too many headers, max allowed is %d", tag, i, maxEgressPolicyEndpointHeaders)
		}

		for j, header := range endpoint.GetHeaders() {
			if len(header.GetName()) > maxEgressPolicyStringFieldLength {
				return invalidf("policy %q rule #%d: inject.from_endpoint header #%d name is too long, max length allowed is %d", tag, i, j, maxEgressPolicyStringFieldLength)
			}
			if !httpguts.ValidHeaderFieldName(header.GetName()) {
				return invalidf("policy %q rule #%d: inject.from_endpoint header #%d has invalid name %q", tag, i, j, header.GetName())
			}

			// The public API accepts a plain value, which is stored as a static value.
			staticValue := header.GetValueFrom().GetStatic()
			if header.GetValueFrom() == nil {
				staticValue = header.GetValue()
			}
			headerSecretID := header.GetValueFrom().GetFromSecretId()

			if len(staticValue) > maxEgressPolicyStringFieldLength {
				return invalidf("policy %q rule #%d: inject.from_endpoint header #%d static value is too long, max length allowed is %d", tag, i, j, maxEgressPolicyStringFieldLength)
			}
			if staticValue != "" && !httpguts.ValidHeaderFieldValue(staticValue) {
				return invalidf("policy %q rule #%d: inject.from_endpoint header #%d has invalid static value", tag, i, j)
			}
			if len(headerSecretID) > maxEgressPolicyStringFieldLength {
				return invalidf("policy %q rule #%d: inject.from_endpoint header #%d from_secret_id is too long, max length allowed is %d", tag, i, j, maxEgressPolicyStringFieldLength)
			}
			if (staticValue != "") == (headerSecretID != "") {
				return invalidf("policy %q rule #%d: inject.from_endpoint header #%d requires exactly one of static or from_secret_id", tag, i, j)
			}
			if headerSecretID != "" && !isValidSecretID(headerSecretID) {
				return invalidf("policy %q rule #%d: invalid secret id %q", tag, i, headerSecretID)
			}
		}
	}

	switch inject.GetResolutionPolicy() {
	case networkv1beta.EgressPolicySpec_InjectOpts_RESOLUTION_POLICY_UNKNOWN:
	case networkv1beta.EgressPolicySpec_InjectOpts_RESOLUTION_POLICY_ONCE:
		if secretID == "" && endpoint == nil {
			return invalidf("policy %q rule #%d: inject.resolution_policy requires from_secret_id or from_endpoint", tag, i)
		}
	case networkv1beta.EgressPolicySpec_InjectOpts_RESOLUTION_POLICY_WHEN_STALE:
		if endpoint == nil {
			return invalidf("policy %q rule #%d: inject.resolution_policy WHEN_STALE requires from_endpoint", tag, i)
		}
	default:
		return invalidf("policy %q rule #%d: inject.resolution_policy is invalid", tag, i)
	}

	return nil
}

func validateDomainAllowlist(domains []string) error {
	for _, domain := range domains {
		if len(domain) > maxEgressPolicyDomainLength || !allowlistDomainRegex.MatchString(domain) {
			return fmt.Errorf("invalid egress allowlist domain %q: must be a DNS name of up to 256 characters (letters, digits, hyphens, underscores and dots; optional \"*.\" prefix and trailing dot)", domain)
		}
	}
	return nil
}

func validateProxyTarget(target string) error {
	host := target
	if strings.Contains(target, ":") {
		parsedHost, port, err := net.SplitHostPort(target)
		if err != nil {
			return fmt.Errorf("invalid proxy target %q: expected a hostname or host:port", target)
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("invalid proxy target %q: port must be between 1 and 65535", target)
		}
		host = parsedHost
	}
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" {
		return nil
	}
	if strings.Contains(host, "*") {
		return fmt.Errorf("invalid proxy target %q: wildcards are not supported", target)
	}
	return validateDomainAllowlist([]string{host})
}

func isValidSecretID(id string) bool {
	return strings.HasPrefix(id, "sec_") && len(id) > len("sec_")
}

func normalizeEndpointURL(rawURL string) string {
	if schemeEnd := strings.Index(rawURL, "://"); schemeEnd >= 0 && !strings.ContainsAny(rawURL[:schemeEnd], "/?#") {
		return rawURL
	}
	return "https://" + rawURL
}

func validateEndpointURL(rawURL string) error {
	u, err := url.ParseRequestURI(rawURL)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("URL scheme must be http or https")
	}
	if u.Hostname() == "" {
		return fmt.Errorf("URL host is required")
	}
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil {
		if addr.Zone() != "" || !isPublicAddr(addr) {
			return fmt.Errorf("URL host must be a public IP address")
		}
	}
	return nil
}

// isPublicAddr approximates production's public IP check.
func isPublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
}
