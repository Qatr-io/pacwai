import type { ProviderModel } from './api'

/** Maximum catalog size enforced by the backend. */
export const MODEL_CATALOG_LIMIT = 512

/**
 * Merge a discovery run's IDs into the model-catalog draft being edited.
 *
 * Contract (docs/provider-models-plan.md — dynamic model discovery):
 *   - present entries keep their order, enabled flag and default flag;
 *   - only genuinely new IDs are appended, in discovery order, as
 *     {id, enabled: true, is_default: false};
 *   - IDs already in the catalog — or repeated within the discovery list —
 *     are deduped and never re-add or flip an existing row;
 *   - an empty (or fully duplicate) discovery result never clears the catalog;
 *   - additions stop at the backend's 512-entry catalog limit, so a draft can
 *     never become unsavable because discovery returned too many IDs.
 *
 * Pure: neither input is mutated, and the result is always a fresh array.
 * Discovery only pre-fills the draft — persisting still requires an explicit
 * catalog save.
 */
export function mergeDiscoveredModels(
  current: ProviderModel[],
  discovered: string[],
): ProviderModel[] {
  const known = new Set(current.map((m) => m.id))
  const additions: ProviderModel[] = []
  for (const id of discovered) {
    if (known.has(id)) continue
    if (current.length + additions.length >= MODEL_CATALOG_LIMIT) continue
    known.add(id)
    additions.push({ id, enabled: true, is_default: false })
  }
  return additions.length === 0 ? [...current] : [...current, ...additions]
}