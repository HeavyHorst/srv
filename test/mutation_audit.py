#!/usr/bin/env python3
"""Mutation audit for the lifecycle guards.

Each mutant disables one durable guard in a disposable copy of the worktree.
A healthy unmodified baseline is required first. The focused tests must then
fail with a test assertion, not a build error, setup error, or timeout; a
surviving mutant also fails the audit. The original worktree is never modified.
"""

from __future__ import annotations

import json
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
LEGACY_ALLOCATE = (
    r"missing capability not rejected at reserve HA operation ([0-9a-f-]+) stopped at reserved; "
    r"inspect ha operation \1: allocate node 0: Process exited with status 1"
)

MUTANTS = [
    {
        "name": "pool-lost-replica",
        "file": "internal/vmrunner/pool_report.go",
        "old": "c.hold(h.Replica)",
        "new": "c.hold(0)",
        "package": "./internal/vmrunner",
        "test": "TestPoolStateMachine",
        "assertion": r"lost pool promise: got 0 want [1-9]\d*",
    },
    {
        "name": "pool-duplicate-replica",
        "file": "internal/vmrunner/pool_report.go",
        "old": "c.hold(h.Replica)",
        "new": "c.hold(2 * h.Replica)",
        "package": "./internal/vmrunner",
        "test": "TestPoolStateMachine",
        "assertion": r"duplicate pool promise: got [1-9]\d* want \d+",
    },
    {
        "name": "pool-ignore-foreign-lv",
        "file": "internal/vmrunner/pool_report.go",
        "old": "if lv.pool != pool {",
        "new": 'if lv.pool != pool || lv.tags == "" {',
        "package": "./internal/vmrunner",
        "test": "TestPoolStateMachine",
        "assertion": r"wrong thin rewrite charge: got \d+ want [1-9]\d*",
    },
    {
        "name": "pool-unconfirmed-allocation",
        "file": "internal/vmrunner/pool_recovery.go",
        "old": "if found {",
        "new": "if false {",
        "package": "./internal/vmrunner",
        "test": "TestPoolStateMachine",
        "assertion": r"unproven pool charge after (first|second)-created: <nil>",
    },
    {
        "name": "pool-lost-local-writer",
        "file": "internal/vmrunner/pool_budget.go",
        "old": "c.account(&c.Budget, &c.Budget.Promised, size, c.Thin.Chunk)",
        "new": "c.account(&c.Budget, &c.Budget.Promised, 0*size, c.Thin.Chunk)",
        "package": "./internal/vmrunner",
        "test": "TestThinWriteRoundAdmission",
        "assertion": "HA ignored an in-flight writer <nil>",
    },
    {
        "name": "pool-admit-at-stop",
        "file": "internal/vmrunner/pool_budget.go",
        "old": "max(size/10+1, minimum)",
        "new": "max(size/10, minimum)",
        "package": "./internal/vmrunner",
        "test": "TestPoolResourceLimits/metadata",
        "assertion": "90% boundary 0 <nil>",
    },
    {
        "name": "ha-precopy-stale-writer",
        "file": "internal/store/ha_precopy_round.go",
        "old": "if err := currentHAPreCopy(ctx, tx, op); err != nil {\n\t\treturn op, err\n\t}\n\tif err := checkHAPreCopyStart",
        "new": "if err := checkHAPreCopyStart",
        "package": "./internal/store",
        "test": "TestHACommitCompetingActions",
        "assertion": "sync displaced active commit",
    },
    {
        "name": "ha-precopy-wrong-round",
        "file": "internal/store/ha_precopy_commit.go",
        "old": "job.Round < 1 || requested != job.Round-1 ||",
        "new": "job.Round < 1 ||",
        "package": "./internal/store",
        "test": "TestHACommitCompetingActions",
        "assertion": "accepted wrong commit round",
    },
    {
        "name": "ha-precopy-wrong-receipt",
        "file": "internal/store/ha_precopy_commit.go",
        "old": 'err != nil || receipt != job.preCopyReceipt(id, job.Actor, "commit", job.Round-1)',
        "new": 'err != nil || receipt.Action != "precopy-commit"',
        "package": "./internal/store",
        "test": "TestHACommitCompetingActions",
        "assertion": "accepted blocked receipt for active commit",
    },
    {
        "name": "ha-precopy-changed-proof",
        "file": "internal/store/ha_precopy_commit.go",
        "old": 'if step == "committing" && data != job.RoundData {',
        "new": "if false {",
        "package": "./internal/store",
        "test": "TestHACommitLostFinalResponse",
        "assertion": "changed verified proof",
    },
    {
        "name": "ha-precopy-second-recovery-rewinds",
        "file": "internal/store/ha.go",
        "old": "SET phase='recovery_required' WHERE phase IN ('pending','running')",
        "new": (
            "SET phase='recovery_required', step=CASE WHEN phase='recovery_required' THEN 'verified' ELSE step END "
            "WHERE phase IN ('pending','running') OR (phase='recovery_required' AND step='committing')"
        ),
        "package": "./internal/store",
        "test": "TestHAPreCopyStateMachine",
        "assertion": r"lost commit binding\{\{.+ recovery_required verified precopy-(enable|disable) .+\} <nil>",
    },
    {
        "name": "ha-precopy-abort-decision",
        "file": "internal/store/ha_precopy.go",
        "old": 'stopped := job.Step == "stopped" ||',
        "new": 'stopped := job.Step == "committing" || job.Step == "stopped" ||',
        "package": "./internal/store",
        "test": "TestHAPreCopyStateMachine",
        "assertion": "rolled back durable decision",
    },
    {
        "name": "ha-precopy-revive-displaced-owner",
        "file": "internal/store/ha_rejoin.go",
        "old": '"finalizing", "verified", "aborting"}, job.Step)',
        "new": '"finalizing", "verified", "committing", "aborting"}, job.Step)',
        "package": "./internal/store",
        "test": "TestHACommitDecision/disable",
        "assertion": "resurrected displaced owner",
    },
    {
        "name": "ha-standby-cold-access",
        "file": "internal/provision/cold_disk.go",
        "old": "if err := p.store.CheckHAFence(ctx, name); err != nil {",
        "new": "if err := p.store.CheckHAFence(ctx, name); err != nil && action != \"status\" {",
        "package": "./internal/provision",
        "test": "TestHAProvisionPolicyMatrix/standby/status",
        "assertion": r'unexpected cold storage actions: \[status\]\ngot <nil>, want "instance \\"demo\\" is fenced by HA operation [0-9a-f-]+"',
    },
    {
        "name": "ha-init-legacy-runner",
        "file": "internal/service/ha_change.go",
        "old": "node != 2 && !res.WitnessFirst",
        "new": "false",
        "package": "./internal/service",
        "test": "TestHACoordination/failure-old-peer",
        "assertion": LEGACY_ALLOCATE,
    },
    {
        "name": "ha-init-legacy-pool-runner",
        "file": "internal/service/ha_change.go",
        "old": "node != 2 && !res.PoolAdmission",
        "new": "false",
        "package": "./internal/service",
        "test": "TestHACoordination/failure-old-pool-peer",
        "assertion": LEGACY_ALLOCATE,
    },
    {
        "name": "ha-init-skip-link",
        "file": "internal/vmrunner/ha_apply.go",
        "old": "case \"configured/ready\":\n\t\tif node == 2 {",
        "new": "case \"configured/ready\":\n\t\tif true {",
        "package": "./internal/vmrunner",
        "test": "TestHAInterruptedSteps",
        "assertion": "accepted wrong data link transition 0 ready",
    },
    {
        "name": "ha-live-rejoin-revive-after-stop",
        "file": "internal/vmrunner/ha_rejoin.go",
        "old": "(!r.LiveStopped || proof.Stopped) && ",
        "new": "",
        "package": "./internal/vmrunner",
        "test": "TestHARejoinStoppedReservation",
        "assertion": "lost stopped-only fence on restart",
    },
    {
        "name": "ha-live-rejoin-legacy-protocol",
        "file": "internal/vmrunner/ha_rejoin.go",
        "old": "return p.Version == 1 && boot !=",
        "new": "return p.Version == 0 || p.Version == 1 && boot !=",
        "package": "./internal/vmrunner",
        "test": "TestHARejoinProtocol/rejoin-link",
        "assertion": "accepted live protocol 0",
    },
    {
        "name": "ha-live-rejoin-wrong-node-boot",
        "file": "internal/service/ha_rejoin.go",
        "old": "p.ExpectedBoot == live.Boots[node]",
        "new": "live.Boots[node] != \"\"",
        "package": "./internal/service",
        "test": "TestHALivePeerBootBinding",
        "assertion": "accepted returning boot on witness",
    },
    {
        "name": "ha-live-rejoin-foreign-grant",
        "file": "internal/vmrunner/ha_rejoin.go",
        "old": "g.OperationID != r.Request.OperationID || ",
        "new": "",
        "package": "./internal/vmrunner",
        "test": "TestHALiveLineage",
        "assertion": "accepted wrong operation",
    },
    {
        "name": "ha-live-rejoin-stale-boot",
        "file": "internal/vmrunner/ha_rejoin.go",
        "old": "a.HostBootID == boot && ",
        "new": "",
        "package": "./internal/vmrunner",
        "test": "TestHALiveRejoinIdentity",
        "assertion": "accepted wrong boot",
    },
    {
        "name": "ha-live-rejoin-mode-change",
        "file": "internal/vmrunner/ha_rejoin.go",
        "old": "reflect.DeepEqual(proof.Live, r.LiveOwner) &&",
        "new": "(proof.Live == nil || reflect.DeepEqual(proof.Live, r.LiveOwner)) &&",
        "package": "./internal/vmrunner",
        "test": "TestHALiveRejoinIdentity",
        "assertion": "accepted live to stopped replay",
    },
    {
        "name": "ha-live-rejoin-substituted-inode",
        "file": "internal/vmrunner/ha_live_devices.go",
        "old": " || open.st.Ino != jailed[i].Ino",
        "new": "",
        "package": "./internal/vmrunner",
        "test": "TestLiveHADevicesExactOpens",
        "assertion": "accepted alias",
    },
    {
        "name": "ha-live-rejoin-empty-bitmap",
        "file": "internal/vmrunner/ha_lineage.go",
        "old": "case bc == ac || b.OutOfSync == 0:",
        "new": "case bc == ac || !live && b.OutOfSync == 0:",
        "package": "./internal/vmrunner",
        "test": "TestHALiveLineage",
        "assertion": "zero delta: <nil>",
    },
    {
        "name": "ha-rejoin-wrong-direction",
        "file": "internal/vmrunner/ha_lineage.go",
        "old": "case bc != ac && ba != ac:",
        "new": "case bc != ac && ba == 0:",
        "package": "./internal/vmrunner",
        "test": "TestHALineage",
        "assertion": "accepted wrong bitmap",
    },
    {
        "name": "ha-rejoin-equal-uuid-only",
        "file": "internal/vmrunner/ha_lineage.go",
        "old": " || b.Digest != a.Digest",
        "new": "",
        "package": "./internal/vmrunner",
        "test": "TestHALineage",
        "assertion": "accepted different payload without a delta",
    },
    {
        "name": "ha-accept-old-promotion-boot",
        "file": "internal/service/ha_promotion.go",
        "old": " || r.BootID != b.Request.TakeoverBoot",
        "new": "",
        "package": "./internal/service",
        "test": "TestHATakeoverLostPromotionReply",
        "assertion": "accepted stale promotion receipt",
    },
    {
        "name": "ha-ignore-restart-inhibition",
        "file": "internal/service/ha_takeover.go",
        "old": "&& o.Inhibited &&",
        "new": "&&",
        "package": "./internal/service",
        "test": "TestHAFenceProof",
        "assertion": "accepted restart allowed",
    },
    {
        "name": "ha-restore-stale-owner",
        "file": "internal/store/ha_reject.go",
        "old": "prior != previous",
        "new": "prior.ID != previous.ID",
        "package": "./internal/store",
        "test": "TestHARejectSwitch",
        "assertion": "restored stale owner",
    },
    {
        "name": "ha-reuse-drbd-minor",
        "file": "internal/vmrunner/ha_boot.go",
        "old": "|| seen[minor] ||",
        "new": "||",
        "package": "./internal/vmrunner",
        "test": "TestHABootDriveOrder",
        "assertion": "accepted reused root minor",
    },
    {
        "name": "ha-backup-duplicate-request",
        "file": "internal/vmrunner/ha_live_backup.go",
        "old": "unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil",
        "new": "unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); false && err != nil",
        "package": "./internal/vmrunner",
        "test": "TestHABackupStateMachine",
        "assertion": "duplicate HA request bypassed resource lock",
    },
    {
        "name": "ha-backup-stale-boot",
        "file": "internal/vmrunner/ha_backup_recovery.go",
        "old": "r.BootID != b.Owner.BootID || !reflect.DeepEqual(r.Request, q)",
        "new": "!reflect.DeepEqual(r.Request, q)",
        "package": "./internal/vmrunner",
        "test": "TestHABackupStateMachine",
        "assertion": "recovered backup against another owner boot",
    },
    {
        "name": "ha-backup-unconfirmed-thaw",
        "file": "internal/vmrunner/ha_backup_recovery.go",
        "old": 'if b.Phase == "capturing" {',
        "new": 'if false && b.Phase == "capturing" {',
        "package": "./internal/vmrunner",
        "test": "TestHABackupStateMachine",
        "assertion": "recovered live guest without thaw",
    },
    {
        "name": "ha-backup-skipped-cleanup",
        "file": "internal/vmrunner/ha_backup_recovery.go",
        "old": "slices.Backward(pending)",
        "new": "slices.Backward(pending[:0])",
        "package": "./internal/vmrunner",
        "test": "TestHABackupStateMachine",
        "assertion": r'wrong HA snapshot removal count for \S+: want 1, log ""',
    },
    {
        "name": "ha-backup-missing-release",
        "file": "internal/vmrunner/ha_capture.go",
        "old": 'return time.Time{}, errors.New("HA snapshot set or cleanup not confirmed")',
        "new": "return result.Captured, nil",
        "package": "./internal/vmrunner",
        "test": "TestHACaptureStream/v2/missing-release",
        "assertion": "accepted HA stream: missing-release",
    },
    {
        "name": "ha-backup-freeze-at-deadline",
        "file": "internal/vmrunner/ha_capture.go",
        "old": "if !time.Now().Before(limit) || ctx.Err() != nil {",
        "new": "if time.Now().After(limit) || ctx.Err() != nil {",
        "package": "./internal/vmrunner",
        "test": "TestHACaptureDeadlines/0s",
        "assertion": "freeze authorized at or after deadline",
    },
    {
        "name": "ha-backup-return-at-deadline",
        "file": "internal/vmrunner/ha_return.go",
        "old": "int64(HAStreamTimeout), int64(time.Second))) >= 0",
        "new": "int64(HAStreamTimeout), int64(time.Second))) > 0",
        "package": "./internal/vmrunner",
        "test": "TestHAReturnDeadlineBoundary",
        "assertion": "wrong return deadline: delta=false offset=0",
    },
    {
        "name": "ha-backup-expired-parent",
        "file": "internal/vmrunner/ha_delta.go",
        "old": "at.Unix()-full >= 7*24*60*60",
        "new": "at.Unix()-full > 7*24*60*60",
        "package": "./internal/vmrunner",
        "test": "TestHADeltaParentAgeAtCut",
        "assertion": "incorrect oldest disk expiry 0s",
    },
    {
        "name": "ha-backup-use-candidate",
        "file": "internal/vmrunner/ha_reference_delta.go",
        "old": "validHAIndexes(ref.IndexHashes, len(b.Binding.Disks)) && slices.Equal(b.Delta.IndexHashes, ref.IndexHashes)",
        "new": "(ref.IndexHashes == nil || slices.Equal(b.Delta.IndexHashes, ref.IndexHashes))",
        "package": "./internal/vmrunner",
        "test": "TestHABackupStateMachine",
        "assertion": "wrong parent eligibility after recovery",
    },
    {
        "name": "ha-backup-removing-parent",
        "file": "internal/vmrunner/ha_reference_delta.go",
        "old": "ref != nil && !ref.Removing && b.Delta != nil",
        "new": "ref != nil && b.Delta != nil",
        "package": "./internal/vmrunner",
        "test": "TestHAReferenceRecovery/comparison/removing",
        "assertion": "accepted parent pending removal",
    },
    {
        "name": "ha-backup-skip-metadata-release",
        "file": "internal/vmrunner/ha_reference_delta.go",
        "old": "if err := pool.checkHAMetadata(ctx, disks[0].registry); err != nil {",
        "new": "if false {",
        "package": "./internal/vmrunner",
        "test": "TestHAReferenceRecovery/comparison/held_metadata",
        "assertion": "unexpected recovery result <nil>",
    },
    {
        "name": "ha-backup-skipped-resync-after-uncertain-put",
        "file": "internal/offsite/store.go",
        "old": "if uncertain {",
        "new": "if false && uncertain {",
        "package": "./internal/offsite",
        "test": "TestLiveManifestSyncFailure",
        "assertion": r'unexpected publication: id="[^"]+" writes=1 err=<nil>',
    },
    {
        "name": "ha-backup-recovery-digest",
        "file": "internal/offsite/publication.go",
        "old": 'if fmt.Sprintf("%x", sha256.Sum256(data)) != digest {',
        "new": 'if false && fmt.Sprintf("%x", sha256.Sum256(data)) != digest {',
        "package": "./internal/provision",
        "test": "TestHAPublicationStateMachine",
        "assertion": "resolved changed HA manifest after crash",
    },
    {
        "name": "ha-backup-recovery-missing-chunk",
        "file": "internal/offsite/publication.go",
        "old": "if err := s.checkPresence(ctx, m); err != nil {",
        "new": "if false {",
        "package": "./internal/provision",
        "test": "TestHAPublicationStateMachine",
        "assertion": "resolved HA publication with missing chunk",
    },
    {
        "name": "ha-backup-wrong-confirmation",
        "file": "internal/offsite/store.go",
        "old": "hashes[key] = d.IndexHash",
        "new": "hashes[key] = d.BlockDigest",
        "package": "./internal/provision",
        "test": "TestHAPublicationStateMachine",
        "assertion": "confirmation does not match published disk index",
    },
    {
        "name": "ha-backup-changed-policy",
        "file": "internal/offsite/maintenance.go",
        "old": 'if found != nil || m.PolicyHash != policy {',
        "new": 'if found != nil {',
        "package": "./internal/provision",
        "test": "TestHAPublicationStateMachine",
        "assertion": "HA slot accepted changed policy",
    },
    {
        "name": "offsite-promote-failed-image",
        "file": "internal/provision/offsite.go",
        "old": "inst.ID, c.scope, generation, published)",
        "new": "inst.ID, c.scope, generation, true)",
        "package": "./internal/provision",
        "test": "TestOffsiteImagePublication",
        "assertion": "failed generation promoted",
    },
    {
        "name": "offsite-stale-parent",
        "file": "internal/offsite/delta.go",
        "old": "age >= 0 && age < 168*time.Hour",
        "new": "age >= 0",
        "package": "./internal/offsite",
        "test": "TestDeltaParentValidation",
        "assertion": r"expired parent did not trigger full read .*",
    },
    {
        "name": "offsite-unbound-blocks",
        "file": "internal/offsite/chunks.go",
        "old": "err != nil || got != d.BlockDigest",
        "new": "err != nil || got == \"\"",
        "package": "./internal/offsite",
        "test": "TestDeltaParentValidation",
        "assertion": "ignored block digest",
    },
    {
        "name": "thin-ignored-discard",
        "file": "internal/vmrunner/block_snapshot_delta.go",
        "old": "if fields[1] == \"same\" {",
        "new": "if fields[1] == \"same\" || fields[1] == \"left_only\" {",
        "package": "./internal/vmrunner",
        "test": "TestBackupThinDelta",
        "assertion": r"unexpected ranges .*",
    },
    {
        "name": "offsite-skipped-confirmation",
        "file": "internal/vmrunner/block_snapshot_refs.go",
        "old": "if next == c {",
        "new": "if next == c || b.Scope != \"\" {",
        "package": "./internal/vmrunner",
        "test": "TestOffsiteReferences",
        "assertion": "no matching pending backup",
    },
    {
        "name": "offsite-duplicate-slot",
        "file": "internal/offsite/store.go",
        "old": 'if err != nil || committed.ID != "" {',
        "new": 'if err != nil {',
        "package": "./internal/offsite",
        "test": "TestSeriesSlotReplay",
        "assertion": r".* 2 <nil>",
    },
    {
        "name": "offsite-legacy-vacuum",
        "file": "internal/offsite/vacuum.go",
        "old": "initialized, err := s.Has(ctx, identityKey)",
        "new": "initialized := false",
        "package": "./internal/offsite",
        "test": "TestInitializedStoreProtectsLegacyHistory",
        "assertion": r"legacy timer raced first managed upload .*",
    },
    {
        "name": "offsite-conflicting-policy",
        "file": "internal/offsite/maintenance.go",
        "old": "if !p.TestOnly && latest.PolicyHash != p.PolicyHash {",
        "new": "if false {",
        "package": "./internal/offsite",
        "test": "TestSeriesMaintenance",
        "assertion": "accepted conflicting replacement policy",
    },
    {
        "name": "migration-dual-decision",
        "file": "internal/store/migration.go",
        "old": "return_outcome=?, phase=? WHERE instance_id=? AND token=? AND phase=?",
        "new": "return_outcome=?, phase=? WHERE instance_id=? AND token=? AND ? IS NOT NULL",
        "package": "./internal/store",
        "test": "TestTransitionMigration",
        "assertion": r"expected one winner, got .+",
    },
    {
        "name": "migration-unbound-release",
        "file": "internal/vmrunner/migration_disk.go",
        "old": "canonicalColdUUID(key) && d.ReleaseHash == releaseHash(key)",
        "new": "canonicalColdUUID(key)",
        "package": "./internal/vmrunner",
        "test": "TestMigrationReleaseBinding",
        "assertion": r"wrong sealed pack grant",
    },
    {
        "name": "migration-forget-pending-writes",
        "file": "internal/coldstore/receive_budget.go",
        "old": "b.pending += commandMetadata",
        "new": "b.pending = commandMetadata",
        "package": "./internal/coldstore",
        "test": "TestReceiveBudgetDelayedWrites",
        "assertion": r"END not withheld: <nil>",
    },
    {
        "name": "migration-missing-dirty-range",
        "file": "internal/vmrunner/migration_set.go",
        "old": "if buf.changes != nil {",
        "new": "if false {",
        "package": "./internal/vmrunner",
        "test": "TestMigrationLVPackedRange",
        "assertion": r"incorrect dirty ranges \[\]",
    },
    {
        "name": "pool-resize-request",
        "file": "internal/store/sqlite.go",
        "old": "DELETE FROM memory_pool_resizes WHERE pool_id = ? AND request_id = ?",
        "new": "DELETE FROM memory_pool_resizes WHERE pool_id = ? AND ? IS NOT NULL",
        "package": "./internal/store",
        "test": "TestFinishMemoryPoolResizeRejectsStaleRequest",
        "assertion": (
            r"accepted stale finish with pending \{RequestID:current .+\}"
            r"(?:\nstale finish changed pool: \{.+\}, <nil>)?"
        ),
    },
    {
        "name": "cache-stop-command",
        "file": "internal/store/requests.go",
        "old": "AND command='stop' AND phase='admitted'",
        "new": "AND phase='admitted'",
        "package": "./internal/store",
        "test": "TestBeginOrbCacheStopRejectsWrongBinding",
        "assertion": "accepted start as alice",
    },
    {
        "name": "cleanup-tap-identity",
        "file": "internal/store/cleanup.go",
        "old": "AND tap_device=? AND network_cidr=?",
        "new": "AND ? IS NOT NULL AND network_cidr=?",
        "package": "./internal/store",
        "test": "TestCleanupRejectsChangedIdentityAndPartialProof/tap",
        "assertion": "invalid proof committed",
    },
    {
        "name": "finalize-importing-only",
        "file": "internal/store/migration.go",
        "old": "WHERE instance_id = ? AND phase = 'importing'",
        "new": "WHERE instance_id = ?",
        "package": "./internal/store",
        "test": "TestFinalizeImportRejectsAlreadyImportedReceipt",
        "assertion": "finalized without an importing receipt",
    },
    {
        "name": "migration-confirm-generation",
        "file": "internal/provision/precopy.go",
        "old": 'j.Retired, j.Confirmed, j.Pending = j.Confirmed, j.Pending, ""',
        "new": 'j.Retired, j.Confirmed, j.Pending = j.Confirmed, j.Confirmed, ""',
        "package": "./internal/provision",
        "test": "TestMigrationStateMachine",
        "assertion": "confirm: no matching pending pre-copy round",
    },
    {
        "name": "migration-terminal-fence",
        "file": "internal/store/sqlite.go",
        "old": "WHEN NEW.phase IN ('completed','aborted') BEGIN",
        "new": "WHEN 0 BEGIN",
        "package": "./internal/store",
        "test": "TestMigrationAbortRetiresPreCopy",
        "assertion": "abort left live fence: active pre-copy; commit or abort it first",
    },
    {
        "name": "volume-revoke-start",
        "file": "internal/store/migration.go",
        "old": "DELETE FROM migration_starts WHERE instance_id=?`, instanceID)",
        "new": "DELETE FROM migration_starts WHERE instance_id=? AND 0`, instanceID)",
        "package": "./internal/provision",
        "test": "TestVolumeMigrationStartGrant",
        "assertion": "peer grant survived detach",
    },
    {
        "name": "migration-start-grant-peer",
        "file": "internal/store/migration.go",
        "old": "AND token=? AND peer=? AND login=?",
        "new": "AND token=? AND ? IS NOT NULL AND login=?",
        "package": "./internal/provision",
        "test": "TestMigrationStateMachine",
        "assertion": "foreign peer consumed start grant",
    },
    {
        "name": "migration-downtime-budget",
        "file": "internal/provision/precopy.go",
        "old": "if est > j.Budget {",
        "new": "if false {",
        "package": "./internal/provision",
        "test": "TestMigrationStateMachine",
        "assertion": "cutover ignored downtime budget",
    },
    {
        "name": "migration-ignore-dirty-growth",
        "file": "internal/provision/precopy.go",
        "old": "float64(m.Bytes)*(projected-1) + float64(j.RemainingBytes)",
        "new": "float64(m.Bytes)*(projected-projected) + float64(j.RemainingBytes)",
        "package": "./internal/provision",
        "test": "TestPreCopyBudgetDependsOnDirtyRate/busy",
        "assertion": "high dirty rate allowed cutover .*prepared.*",
    },
    {
        "name": "cleanup-fence-delete",
        "file": "internal/store/cleanup.go",
        "old": "DELETE FROM cleanup_fences WHERE instance_id=? AND request_id=?",
        "new": "SELECT 1 WHERE 0",
        "package": "./internal/store",
        "test": "TestCrashConsistency/cleanup/clean-close",
        "assertion": (
            r"cleanup fence = true, want false"
            r"(?:\ncleanup receipt \S+ coexists with a fence on \S+)?"
            r'(?:\ncleanup fence exists but instance \S+ is "deleted")?'
            r"(?:\ncleanup fence \S+ lacks an interrupted request: \{.+ Phase:done ExitCode:0\})?"
        ),
    },
    {
        "name": "cleanup-deleting-state",
        "file": "internal/store/cleanup.go",
        "old": "AND state='deleting' AND (kind='vm' OR NOT EXISTS",
        "new": "AND state IN ('deleting','ready') AND (kind='vm' OR NOT EXISTS",
        "package": "./internal/store",
        "test": "TestCleanupCommitRejectsReadyInstanceWithFence",
        "assertion": "commit accepted a ready instance with a fence",
    },
    {
        "name": "admit-rebinding",
        "file": "internal/store/requests.go",
        "old": "if old.Command != r.Command || old.Name != r.Name || old.Arguments != r.Arguments {",
        "new": "if false && (old.Command != r.Command || old.Name != r.Name || old.Arguments != r.Arguments) {",
        "package": "./internal/store",
        "test": "TestLifecycleStateMachine",
        "assertion": r"request \S+ accepted a changed binding: admitted=false",
    },
    {
        "name": "begin-request-phase",
        "file": "internal/store/requests.go",
        "old": "UPDATE lifecycle_requests SET phase='executing' WHERE id=? AND actor=? AND phase='admitted'",
        "new": "UPDATE lifecycle_requests SET phase='executing' WHERE id=? AND actor=?",
        "package": "./internal/store",
        "test": "TestLifecycleStateMachine",
        "assertion": r'terminal request \S+ began execution|begin request \S+ succeeded in phase "\w+"',
    },
    {
        "name": "reserve-collision-guard",
        "file": "internal/store/migration.go",
        "old": '''if n != 1 {
		return fmt.Errorf("import instance ID %q already exists", r.InstanceID)
	}''',
        "new": '''if false && n != 1 {
		return fmt.Errorf("import instance ID %q already exists", r.InstanceID)
	}''',
        "package": "./internal/store",
        "test": "TestLifecycleStateMachine",
        "assertion": r"reserve import \S+ succeeded with an existing instance",
    },
    {
        "name": "finalize-receipt-phase",
        "file": "internal/store/migration.go",
        "old": '''	result, err = tx.ExecContext(ctx, `UPDATE import_receipts SET phase = 'imported' WHERE instance_id = ? AND phase = 'importing'`, instanceID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("import receipt missing: %v", err)
	}
''',
        "new": "",
        "package": "./internal/store",
        "test": "TestLifecycleStateMachine",
        "assertion": r"import receipt \S+ = \{.+ Phase:importing\}, want \{.+ Phase:imported\}",
    },
    {
        "name": "policy-delete-migration",
        "file": "internal/provision/cleanup.go",
        "old": 'if err == nil && !moved && migration.Phase != "aborted" {',
        "new": 'if false && err == nil && !moved && migration.Phase != "aborted" {',
        "package": "./internal/provision",
        "test": "TestProvisionPolicyMatrix/policy-preparing-none-none",
        "assertion": r'DeleteWithProof\(\) succeeded in migration="preparing" import="" fence=""',
    },
    {
        "name": "policy-prepare-import-fence",
        "file": "internal/provision/migration.go",
        "old": '''	if err == nil && r.Phase != "imported" {
		return fmt.Errorf("instance %q is fenced by incomplete import", name)
	}
''',
        "new": '''	if false && err == nil && r.Phase != "imported" {
		return fmt.Errorf("instance %q is fenced by incomplete import", name)
	}
''',
        "package": "./internal/provision",
        "test": "TestProvisionPolicyMatrix/policy-none-importing-none",
        "assertion": r'PrepareMigration\(\) succeeded in fence="" import="importing"',
    },
    {
        "name": "dispatch-create-refusal-only",
        "file": "cmd/srv-orb-dispatch/main.go",
        "old": "if errors.As(err, &exit) && exit.ExitCode() == model.ExitCreateRejected {",
        "new": "if errors.As(err, &exit) {",
        "package": "./cmd/srv-orb-dispatch",
        "test": "TestFreshComputeRecovery/rejected-create",
        "assertion": "uncertain successor creation was adopted or retried",
    },
]


def copy_worktree(destination: Path) -> None:
    shutil.copytree(
        ROOT,
        destination,
        ignore=shutil.ignore_patterns(".git", ".amp", "dist", ".hegel", "testdata"),
    )


def run_focused(worktree: Path, package: str, test: str) -> subprocess.CompletedProcess[str]:
    run = "/".join(f"^{re.escape(part)}$" for part in test.split("/"))
    return subprocess.run(
        ["go", "test", "-json", "-count=1", "-timeout=180s", package, "-run", run],
        cwd=worktree,
        capture_output=True,
        text=True,
        timeout=240,
    )


def check_result(
    result: subprocess.CompletedProcess[str], package: str, test: str, assertion: str | None = None
) -> str | None:
    """Require the entire selected test path to pass, or fail for this assertion."""
    if any(not line.startswith("go: downloading ") for line in result.stderr.splitlines()):
        return f"unexpected go test stderr: {result.stderr[-1000:]}"
    if result.returncode != (0 if assertion is None else 1):
        return "survived" if result.returncode == 0 else f"go test exited {result.returncode}"

    # An exact -run still runs parents when the selected subtest doesn't exist.
    # Require run and terminal events for every component and the package.
    parts = test.split("/")
    path = ["/".join(parts[:i]) for i in range(1, len(parts) + 1)]
    status = "pass" if assertion is None else "fail"
    started = [("start", None)] + [("run", name) for name in path]
    expected = started + [(status, name) for name in reversed(path)] + [(status, None)]
    events = []
    diagnostics = []
    for line in result.stdout.splitlines():
        try:
            event = json.loads(line)
        except ValueError:
            return "invalid go test JSON"
        if not isinstance(event, dict) or event.get("Package") != "srv/" + package.removeprefix("./"):
            return "unexpected package or build event"
        action, name = event.get("Action"), event.get("Test")
        if action != "output":
            events.append((action, name))
            continue
        output = event.get("Output")
        if not isinstance(output, str):
            return "invalid go test output event"
        if re.search(r"panic:|fatal error:|signal:|test timed out|build failed|setup failed|WARNING: DATA RACE", output):
            return f"abnormal test failure: {output.strip()}"
        # Match all Go and Hegel diagnostics, not a substring in a trace or
        # one expected message mixed with an unrelated setup/cleanup failure.
        diagnostic = re.fullmatch(r"(?:\S+\.go:\d+|failure(?: in worker \d+)?): (.+)", output.strip())
        if assertion is not None and diagnostic:
            if name != test or events != started:
                return f"unexpected diagnostic outside {test}: {output.strip()}"
            diagnostics.append(diagnostic[1])
    if events != expected:
        return f"expected {test} to {status}, got {events}"
    if assertion is not None and not re.fullmatch(assertion, "\n".join(diagnostics)):
        return f"{test} expected assertion {assertion}, got {diagnostics}"
    return None


def main() -> int:
    failures: list[str] = []
    with tempfile.TemporaryDirectory(prefix="srv-mutation-audit-") as tmp:
        worktree = Path(tmp) / "repo"
        copy_worktree(worktree)

        # A failing baseline would make every mutant look detected.
        for package, test in dict.fromkeys((m["package"], m["test"]) for m in MUTANTS):
            try:
                result = run_focused(worktree, package, test)
            except subprocess.TimeoutExpired:
                failures.append(f"baseline {package} {test}: timed out")
                continue
            if error := check_result(result, package, test):
                failures.append(f"baseline {package} {test}: {error}\n{result.stdout[-2000:]}")
        if failures:
            print("\nMutation audit failed:", file=sys.stderr)
            for failure in failures:
                print(f"  - {failure}", file=sys.stderr)
            return 1

        for mutant in MUTANTS:
            path = worktree / mutant["file"]
            original = path.read_text()
            if mutant["old"] not in original:
                failures.append(f"{mutant['name']}: anchor not found")
                continue
            path.write_text(original.replace(mutant["old"], mutant["new"], 1))
            try:
                result = run_focused(worktree, mutant["package"], mutant["test"])
            except subprocess.TimeoutExpired:
                failures.append(f"{mutant['name']}: timed out")
                continue
            finally:
                path.write_text(original)
            if error := check_result(result, mutant["package"], mutant["test"], mutant["assertion"]):
                failures.append(f"{mutant['name']}: {error}\n{result.stdout[-2000:]}")
            else:
                print(f"detected: {mutant['name']}")

    if failures:
        print("\nMutation audit failed:", file=sys.stderr)
        for failure in failures:
            print(f"  - {failure}", file=sys.stderr)
        return 1
    print(f"\nAll {len(MUTANTS)} mutants detected.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
