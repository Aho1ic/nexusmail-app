//go:build sqlite_fts5

package sqlite

import (
	"context"
	"testing"

	"nexusmail/internal/ports"
	"nexusmail/internal/repository/gatewaycontract"
)

func TestGatewayTenantStoreContractSQLite(t *testing.T) {
	store := openTestStore(t)
	gatewaycontract.Run(t, store)
}

func TestGatewayQuotaContractSQLite(t *testing.T) {
	store := openTestStore(t)
	gatewaycontract.RunQuota(t, store)
	gatewaycontract.RunLedgerGuard(t, store, store)
}

// TestGatewayProvisioningContractSQLite is the regression for the create path that failed on a
// fresh deployment: no prior EnsureTenant, so the create must provision the owner itself.
func TestGatewayProvisioningContractSQLite(t *testing.T) {
	gatewaycontract.RunProvisioning(t, openTestStore(t))
}

func TestGatewayInboundContractSQLite(t *testing.T) {
	store := openTestStore(t)
	gatewaycontract.RunInbound(t, store)
}

func TestGatewayContentDedupContractSQLite(t *testing.T) {
	store := openTestStore(t)
	gatewaycontract.RunContentDedup(t, store)
}

func TestGatewayConcurrentDuplicateContractSQLite(t *testing.T) {
	store := openTestStore(t)
	gatewaycontract.RunConcurrentDuplicateInbound(t, store)
}

func TestGatewayRecipientResolutionContractSQLite(t *testing.T) {
	store := openTestStore(t)
	gatewaycontract.RunRecipientResolution(t, store)
}

func TestGatewayExpiryAndPurgeContractSQLite(t *testing.T) {
	store := openTestStore(t)
	gatewaycontract.RunExpiryAndPurge(t, store)
}

func TestGatewayAddressTombstoneContractSQLite(t *testing.T) {
	gatewaycontract.RunAddressTombstone(t, openTestStore(t), AddressDigest)
}

func TestGatewayQuotaRetentionContractSQLite(t *testing.T) {
	gatewaycontract.RunQuotaRetention(t, openTestStore(t))
}

func TestGatewayAddressDigestNormalizationSQLite(t *testing.T) {
	gatewaycontract.DigestCaseNormalizationReportsAreConsistent(t, openTestStore(t), AddressDigest)
}

func TestGatewayOutboxDispatchContractSQLite(t *testing.T) {
	store := openTestStore(t)
	gatewaycontract.RunOutboxDispatch(t, store, store, func(t *testing.T, id int64) (int64, bool) {
		t.Helper()
		var dispatched *int64
		if err := store.sqlDB.QueryRowContext(context.Background(),
			`SELECT dispatched_at_ms FROM gw_event_outbox WHERE id = ?`, id,
		).Scan(&dispatched); err != nil {
			t.Fatalf("read dispatched_at_ms of event %d: %v", id, err)
		}
		if dispatched == nil {
			return 0, false
		}
		return *dispatched, true
	})
}

func TestGatewayPaidSourceContractSQLite(t *testing.T) {
	gatewaycontract.RunPaidSource(t, openTestStore(t))
}

// TestGatewayAppliedConfigContractSQLite runs the applied-configuration cases the PostgreSQL store runs too, because
// the allocation gate reads this record on both backends (§17.3, §13.5).
func TestGatewayAppliedConfigContractSQLite(t *testing.T) {
	gatewaycontract.RunAppliedConfig(t, func(t *testing.T) ports.ConfigApplier { return openTestStore(t) })
}

// TestGatewayCommandApplyContractSQLite covers the control-plane command protocol (§11.7, §13.5) on this
// backend. The same suite runs against PostgreSQL, because the official deployment uses that one and a grant
// that applies differently depending on where it was deployed is an entitlement nobody can reason about.
func TestGatewayCommandApplyContractSQLite(t *testing.T) {
	gatewaycontract.RunCommandApply(t, openTestStore(t))
	gatewaycontract.RunGrantWindows(t, openTestStore(t))
}

// TestGatewayOutboxConcurrentClaimSQLite races several dispatchers against one queue. On this
// backend serialisation comes from the store's write mutex rather than from SKIP LOCKED, so the
// race is a different mechanism and deserves its own run.
func TestGatewayOutboxConcurrentClaimSQLite(t *testing.T) {
	store := openTestStore(t)
	gatewaycontract.RunOutboxConcurrentClaim(t, store, store)
}

func TestGatewayCapacityReleaseOnRemovalContract(t *testing.T) {
	gatewaycontract.RunCapacityReleaseOnRemoval(t, openTestStore(t))
}

func TestGatewayReadLeaseRenewalContract(t *testing.T) {
	gatewaycontract.RunReadLeaseRenewal(t, openTestStore(t))
}

func TestGatewayReceivingLimitContractSQLite(t *testing.T) {
	gatewaycontract.RunReceivingLimit(t, openTestStore(t))
}
