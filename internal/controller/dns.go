package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	cfclient "github.com/mccormickt/cloudflared-gateway/internal/cloudflare"

	"sigs.k8s.io/controller-runtime/pkg/log"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	// annotationDNSManaged, when set to "false" on a Gateway, opts that Gateway
	// out of DNS management even while the controller-wide flag is on.
	annotationDNSManaged = "cloudflared-gateway.jan0ski.net/dns-managed"

	// ownerCommentPrefix tags DNS records this controller creates with the owning
	// Gateway's UID so only records created by this Gateway are updated or deleted.
	ownerCommentPrefix = "cloudflared-gateway:owner="

	// cfargotunnelSuffix is appended to a tunnel ID to form the CNAME target.
	cfargotunnelSuffix = ".cfargotunnel.com"
)

// dnsConflictError reports that one or more desired DNS records collide with
// records not managed by this Gateway. Ownership conflicts are non-transient
// and should be retried on a long periodic interval instead of error backoff.
type dnsConflictError struct {
	msg string
}

func (e *dnsConflictError) Error() string { return e.msg }

// ownerComment returns the ownership marker for records created for this Gateway.
func ownerComment(gw *gwapiv1.Gateway) string {
	return ownerCommentPrefix + string(gw.UID)
}

// gatewayDNSEnabled reports whether DNS management applies to this Gateway.
func gatewayDNSEnabled(gw *gwapiv1.Gateway) bool {
	return !strings.EqualFold(gw.Annotations[annotationDNSManaged], "false")
}

// collectRouteHostnames returns the sorted, deduplicated, normalized set of
// hostnames served by the Gateway's attached HTTP/gRPC/TLS routes.
func collectRouteHostnames(httpRoutes []gwapiv1.HTTPRoute, grpcRoutes []gwapiv1.GRPCRoute, tlsRoutes []gwapiv1.TLSRoute) []string {
	seen := map[string]bool{}
	var out []string
	add := func(hostnames []gwapiv1.Hostname) {
		for _, h := range hostnames {
			name := cfclient.NormalizeDNSName(string(h))
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	for i := range httpRoutes {
		add(httpRoutes[i].Spec.Hostnames)
	}
	for i := range grpcRoutes {
		add(grpcRoutes[i].Spec.Hostnames)
	}
	for i := range tlsRoutes {
		add(tlsRoutes[i].Spec.Hostnames)
	}
	slices.Sort(out)
	return out
}

// matchZone returns the zone whose name is the longest DNS suffix of hostname.
func matchZone(hostname string, zones []cfclient.Zone) (cfclient.Zone, bool) {
	var best cfclient.Zone
	found := false
	for _, z := range zones {
		if z.Name == "" {
			continue
		}
		if hostname == z.Name || strings.HasSuffix(hostname, "."+z.Name) {
			if !found || len(z.Name) > len(best.Name) {
				best, found = z, true
			}
		}
	}
	return best, found
}

// planDNSChanges diffs the desired records for a single zone against the zone's
// current records, restricting mutations to records this controller owns.
func planDNSChanges(desired, current []cfclient.DNSRecord, ownerComment string) (cfclient.DNSChanges, []string) {
	currentByName := map[string]cfclient.DNSRecord{}
	for _, r := range current {
		if existing, ok := currentByName[r.Name]; ok && existing.Comment == ownerComment {
			continue
		}
		currentByName[r.Name] = r
	}

	var changes cfclient.DNSChanges
	var conflicts []string
	desiredNames := map[string]bool{}

	for _, d := range desired {
		desiredNames[d.Name] = true
		cur, ok := currentByName[d.Name]
		switch {
		case !ok:
			changes.Creates = append(changes.Creates, d)
		case cur.Comment != ownerComment:
			conflicts = append(conflicts, d.Name)
		case cur.Content != d.Content || cur.Proxied != d.Proxied:
			d.ID = cur.ID
			changes.Updates = append(changes.Updates, d)
		}
	}

	for _, r := range current {
		if r.Comment == ownerComment && !desiredNames[r.Name] {
			changes.Deletes = append(changes.Deletes, r)
		}
	}
	return changes, conflicts
}

// reconcileDNS ensures a proxied CNAME (hostname → <tunnelID>.cfargotunnel.com)
// exists for each attached route hostname, and prunes owned records for
// hostnames no longer served. When knownZones is non-nil, only zones that hold
// desired hostnames or previously owned records are queried.
func (r *GatewayReconciler) reconcileDNS(ctx context.Context, gw *gwapiv1.Gateway, tunnelID string, hostnames []string, knownZones map[string]bool) (map[string]bool, error) {
	if !r.ManageDNS || !gatewayDNSEnabled(gw) || tunnelID == "" {
		return knownZones, nil
	}
	logger := log.FromContext(ctx)

	zones, err := r.CloudflareClient.ListZones(ctx)
	if err != nil {
		return knownZones, fmt.Errorf("listing zones: %w", err)
	}

	owner := ownerComment(gw)
	target := cfclient.NormalizeDNSName(tunnelID + cfargotunnelSuffix)

	desiredByZone := map[string][]cfclient.DNSRecord{}
	for _, h := range hostnames {
		name := cfclient.NormalizeDNSName(h)
		if name == "" {
			continue
		}
		if strings.HasPrefix(name, "*.") {
			logger.Info("Skipping DNS for wildcard hostname; manage it manually", "hostname", name)
			continue
		}
		zone, ok := matchZone(name, zones)
		if !ok {
			logger.Info("No Cloudflare zone for hostname; skipping DNS record", "hostname", name)
			continue
		}
		desiredByZone[zone.ID] = append(desiredByZone[zone.ID], cfclient.DNSRecord{
			Name:    name,
			Type:    "CNAME",
			Content: target,
			Proxied: true,
			Comment: owner,
		})
	}

	activeZones := map[string]bool{}
	listFailed := false
	var firstErr error
	for _, zone := range zones {
		if knownZones != nil && len(desiredByZone[zone.ID]) == 0 && !knownZones[zone.ID] {
			continue
		}
		current, err := r.CloudflareClient.ListDNSRecords(ctx, zone.ID)
		if err != nil {
			logger.Error(err, "Failed to list DNS records", "zone", zone.Name)
			listFailed = true
			if firstErr == nil {
				firstErr = fmt.Errorf("listing DNS records in zone %q: %w", zone.Name, err)
			}
			if knownZones[zone.ID] || len(desiredByZone[zone.ID]) > 0 {
				activeZones[zone.ID] = true
			}
			continue
		}

		changes, conflicts := planDNSChanges(desiredByZone[zone.ID], current, owner)
		for _, name := range conflicts {
			logger.Info("DNS record exists and is not managed by this Gateway; leaving it untouched", "hostname", name, "zone", zone.Name)
			if firstErr == nil {
				firstErr = &dnsConflictError{
					msg: fmt.Sprintf("DNS record %q in zone %q is not managed by Gateway %s/%s", name, zone.Name, gw.Namespace, gw.Name),
				}
			}
		}
		if len(desiredByZone[zone.ID]) > 0 {
			activeZones[zone.ID] = true
		}
		if changes.Empty() {
			continue
		}
		if err := r.CloudflareClient.ApplyDNSChanges(ctx, zone.ID, changes); err != nil {
			logger.Error(err, "Failed to apply DNS changes", "zone", zone.Name)
			if firstErr == nil {
				firstErr = fmt.Errorf("applying DNS changes in zone %q: %w", zone.Name, err)
			}
			activeZones[zone.ID] = true
			continue
		}
		logger.Info("Applied DNS changes", "zone", zone.Name,
			"created", len(changes.Creates), "updated", len(changes.Updates), "deleted", len(changes.Deletes))
	}
	if knownZones == nil && listFailed {
		return nil, firstErr
	}
	return activeZones, firstErr
}

// teardownDNS deletes every DNS record owned by this Gateway. When knownZones
// is non-nil, only those zones are inspected.
func (r *GatewayReconciler) teardownDNS(ctx context.Context, gw *gwapiv1.Gateway, knownZones map[string]bool) error {
	if !r.ManageDNS {
		return nil
	}
	logger := log.FromContext(ctx)

	zones, err := r.CloudflareClient.ListZones(ctx)
	if err != nil {
		return fmt.Errorf("listing zones: %w", err)
	}

	owner := ownerComment(gw)
	var firstErr error
	for _, z := range zones {
		if knownZones != nil && !knownZones[z.ID] {
			continue
		}
		current, err := r.CloudflareClient.ListDNSRecords(ctx, z.ID)
		if err != nil {
			logger.Error(err, "Cleanup: failed to list DNS records", "zone", z.Name)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		var changes cfclient.DNSChanges
		for _, rec := range current {
			if rec.Comment == owner {
				changes.Deletes = append(changes.Deletes, rec)
			}
		}
		if changes.Empty() {
			continue
		}
		if err := r.CloudflareClient.ApplyDNSChanges(ctx, z.ID, changes); err != nil {
			logger.Error(err, "Cleanup: failed to delete DNS records", "zone", z.Name)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		logger.Info("Cleanup: deleted DNS records", "zone", z.Name, "count", len(changes.Deletes))
	}
	return firstErr
}
