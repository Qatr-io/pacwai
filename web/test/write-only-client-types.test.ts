/**
 * Compile-only contract test for credentials/PAT write-only behavior.
 *
 * This file has no runtime assertions because TypeScript structural typing is
 * the contract being checked: the response types must contain no `token`,
 * while request types must retain it. Run the repository's dedicated script;
 * its explicit tsc flags live in web/package.json because web/tsconfig.json
 * intentionally excludes web/test:
 *
 *     cd web && npm run typecheck:write-only
 */
import { api } from '../src/api.ts'
import type {
  Pat,
  ProjectRepo,
  Repo,
  RepoAccess,
  RepoInput,
  RepoPatch,
  SecretKind,
  UserSecret,
} from '../src/api.ts'

type Equals<A, B> =
  (<T>() => T extends A ? 1 : 2) extends (<T>() => T extends B ? 1 : 2)
    ? true
    : false
type Expect<T extends true> = T
type HasToken<T> = 'token' extends keyof T ? true : false

type SecretCreateInput = Parameters<typeof api.secrets.create>[0]
type SecretCreateResponse = Awaited<ReturnType<typeof api.secrets.create>>

type WorkspaceCreateInput = Parameters<typeof api.repos.wsCreate>[1]
type WorkspaceCreateResponse = Awaited<ReturnType<typeof api.repos.wsCreate>>
type RepoPatchInput = Parameters<typeof api.repos.patch>[1]
type RepoPatchResponse = Awaited<ReturnType<typeof api.repos.patch>>
type ProjectTokenInput = Parameters<typeof api.repos.putProjectToken>[2]
type ProjectTokenResponse = Awaited<ReturnType<typeof api.repos.putProjectToken>>

type PatListResponse = Awaited<ReturnType<typeof api.pats.list>>
type PatSurface = typeof api.pats

export type WriteOnlyClientContractChecks = [
  // Request DTOs keep credentials available for write-only calls.
  Expect<Equals<SecretCreateInput, { kind: SecretKind; token: string }>>,
  Expect<
    Equals<
      WorkspaceCreateInput,
      {
        provider: string
        base_url: string
        owner: string
        name: string
        token: string
        token_access?: RepoAccess
      }
    >
  >,
  Expect<
    Equals<
      RepoPatchInput,
      {
        base_url?: string
        token?: string
        token_access?: RepoAccess
        stage_permissions?: Repo['stage_permissions']
      }
    >
  >,
  Expect<Equals<ProjectTokenInput, { token: string; token_access: RepoAccess }>>,

  // Write responses expose only their metadata resource, never a token.
  Expect<Equals<SecretCreateResponse, { secret: UserSecret }>>,
  Expect<Equals<WorkspaceCreateResponse, { repo: Repo }>>,
  Expect<Equals<RepoPatchResponse, { repo: Repo }>>,
  Expect<Equals<ProjectTokenResponse, { project_repo: ProjectRepo }>>,
  Expect<Equals<PatListResponse, { pats: Pat[] }>>,
  Expect<Equals<HasToken<Pat>, false>>,
  Expect<Equals<'create' extends keyof PatSurface ? true : false, false>>,
]

// A direct compile-time rejection of a token-bearing PAT response. Before the
// field is removed, TypeScript reports an unused @ts-expect-error directive;
// after removal, the directive suppresses the offending property error and this
// compilation remains valid.
const invalidPatWithToken: Pat = {
  id: 'pat_1',
  user_id: 'usr_1',
  name: 'existing CLI token',
  expires_at: null,
  created_at: '2026-01-01T00:00:00Z',
  // @ts-expect-error PAT responses are metadata-only and must not carry token.
  token: 'pac_this_value_must_never_exist_in_a_response',
}
void invalidPatWithToken