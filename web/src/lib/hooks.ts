import { createContext, useContext } from 'react'
import type { MeResponse } from '../api'

const MeCtx = createContext<MeResponse | null>(null)

/** Provides the authenticated user's context (set by RequireAuth). */
export const MeProvider = MeCtx.Provider

/** The current user's context: user + workspace/team memberships. */
export function useMe(): MeResponse {
  const v = useContext(MeCtx)
  if (!v) throw new Error('useMe must be used inside the authenticated layout')
  return v
}
