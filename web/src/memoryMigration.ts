import type { Memory } from './types';

export type ConflictResolutionChoice = '' | 'keep' | 'replace' | 'merge';

export interface MigrationDraft {
  targetSessionId: string;
  confirmed: boolean;
  previewVersion?: string;
  conflicts: Memory[];
  conflictResolution: ConflictResolutionChoice;
  mergedContent: string;
}

export function emptyMigrationDraft(): MigrationDraft {
  return {
    targetSessionId: '',
    confirmed: false,
    conflicts: [],
    conflictResolution: '',
    mergedContent: '',
  };
}

/**
 * Changing the target session MUST immediately clear prior confirmation and stale
 * conflict preview/resolution so an owner can never accidentally confirm a different
 * target session than the one they reviewed.
 */
export function updateMigrationTarget(
  prev: MigrationDraft | undefined,
  nextTargetSessionId: string,
): MigrationDraft {
  const normalized = nextTargetSessionId.trim();
  const base = prev ?? emptyMigrationDraft();
  if (base.targetSessionId === normalized) {
    return base;
  }
  return {
    targetSessionId: normalized,
    confirmed: false,
    conflicts: [],
    conflictResolution: '',
    mergedContent: '',
  };
}

export function applyConflictPreview(
  prev: MigrationDraft | undefined,
  targetSessionId: string,
  conflicts: Memory[],
  legacyContent: string,
  previewVersion?: string,
): MigrationDraft {
  const base = prev ?? emptyMigrationDraft();
  if (base.targetSessionId !== targetSessionId.trim()) {
    // Discard stale preview response if the user already switched target sessions.
    return base;
  }
  const existing = conflicts[0]?.content ?? '';
  const defaultMerged =
    conflicts.length > 0 && existing
      ? `${existing}\n${legacyContent}`.trim()
      : legacyContent;
  return {
    ...base,
    conflicts,
    previewVersion,
    conflictResolution: conflicts.length > 0 ? base.conflictResolution : '',
    mergedContent: base.mergedContent || defaultMerged,
  };
}

export function canSubmitMigration(draft: MigrationDraft | undefined, validSessionIds: string[]): boolean {
  if (!draft) return false;
  if (!draft.targetSessionId || !draft.confirmed) return false;
  if (!validSessionIds.includes(draft.targetSessionId)) return false;
  if (draft.conflicts.length > 0) {
    if (
      draft.conflictResolution !== 'keep' &&
      draft.conflictResolution !== 'replace' &&
      draft.conflictResolution !== 'merge'
    ) {
      return false;
    }
    if (draft.conflictResolution === 'merge' && !draft.mergedContent.trim()) {
      return false;
    }
  }
  return true;
}
