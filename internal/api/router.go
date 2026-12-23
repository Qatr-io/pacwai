package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// Routes builds the /api/v1 router.
func (h *Handler) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.WithValue(middleware.RequestIDKey, "pacwai"), middleware.Recoverer)

	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/healthz", h.Health)
		r.Post("/auth/register", h.Register)
		r.Post("/auth/login", h.Login)

		// OpenCode AI traffic uses its own opaque token and per-request provider
		// resolution. Keep these exact routes outside both /internal and the
		// login/session group below; there is deliberately no wildcard.
		r.Route("/ai-proxy", func(r chi.Router) {
			r.Use(h.requireAIProxy)
			r.Post("/messages", h.AIProxy)
			r.Post("/responses", h.AIProxy)
			r.Post("/chat/completions", h.AIProxy)
		})

		// Internal runner endpoints (S5-b'): authenticated exclusively by the
		// run-scoped GSA token — the sandbox holds no session and no PAT.
		r.Route("/internal", func(r chi.Router) {
			r.Use(h.requireGSA)
			r.Post("/runs/{run_id}/events", h.ReportRunEvent)
			r.Post("/runs/{run_id}/artifact", h.ReportRunArtifact)
		})

		r.Group(func(r chi.Router) {
			r.Use(h.auth.Middleware, h.loadActor)

			r.Post("/auth/logout", h.Logout)
			r.Get("/model-provider-presets", h.ListProviderPresets)

			// The IDE has two independent credentials: the normal login
			// middleware above and the per-session cookie checked here. Both
			// the exact base path and all nested assets use the same guard.
			r.Handle("/vscode/{sessionId}", h.requireIDE(http.HandlerFunc(h.ProxyIDE)))
			r.Handle("/vscode/{sessionId}/*", h.requireIDE(http.HandlerFunc(h.ProxyIDE)))

			r.Route("/pats", func(r chi.Router) {
				r.Get("/", h.ListPats)
				r.Post("/", h.CreatePat)
				r.Delete("/{id}", h.DeletePat)
			})

			r.Get("/workspaces", h.ListMyWorkspaces)

			r.Route("/instance", func(r chi.Router) {
				r.Use(h.requireInstanceAdmin)
				r.Get("/workspaces", h.InstanceListWorkspaces)
				r.Post("/workspaces", h.InstanceCreateWorkspace)
				r.Get("/users", h.InstanceListUsers)
				r.Post("/users", h.InstanceCreateUser)
				r.Patch("/users/{id}", h.InstancePatchUser)
				// Dedicated instance-admin settings (plan §1): the
				// persistent-session storage ceiling, the git-clone
				// host allowlist, and the AI endpoint allowlist. Three
				// dedicated routes, no generic key/value settings API;
				// the values persist in PostgreSQL (instance_setting,
				// migration 0017).
				r.Route("/settings", func(r chi.Router) {
					r.Route("/session-storage", func(r chi.Router) {
						r.Get("/", h.GetInstanceSessionStorageSettings)
						r.Put("/", h.PutInstanceSessionStorageSettings)
					})
					r.Route("/git-clone", func(r chi.Router) {
						r.Get("/", h.GetInstanceGitCloneSettings)
						r.Put("/", h.PutInstanceGitCloneSettings)
					})
					r.Route("/ai-endpoints", func(r chi.Router) {
						r.Get("/", h.GetInstanceAIEndpoints)
						r.Put("/", h.PutInstanceAIEndpoints)
					})
				})
				r.Route("/policy-definitions", func(r chi.Router) {
					r.Get("/", h.InstanceListPolicyDefs)
					r.Post("/", h.InstanceCreatePolicyDef)
				})
				r.Route("/model-providers", func(r chi.Router) {
					r.Get("/", h.InstanceListModelProviders)
					r.Post("/", h.InstanceCreateModelProvider)
					r.Route("/{providerId}/key-override", func(r chi.Router) {
						r.Put("/", h.PutInstanceKeyOverride)
						r.Delete("/", h.DeleteInstanceKeyOverride)
					})
				})
			})

			r.Route("/workspaces/{ref}", func(r chi.Router) {
				r.Get("/", h.GetWorkspace)
				r.Patch("/", h.PatchWorkspace)
				r.Route("/projects", func(r chi.Router) {
					r.Get("/", h.ListProjects)
					r.Post("/", h.CreateProject)
				})
				r.Route("/routines", func(r chi.Router) {
					r.Get("/", h.ListRoutines)
					r.Post("/", h.CreateRoutine)
					r.Route("/{id}", func(r chi.Router) {
						r.Get("/", h.GetRoutine)
						r.Patch("/", h.PatchRoutine)
						r.Delete("/", h.DeleteRoutine)
						r.Get("/runs", h.ListRoutineRuns)
					})
				})
				r.Route("/policy-definitions", func(r chi.Router) {
					r.Get("/", h.ListWSPolicyDefs)
					r.Post("/", h.CreateWSPolicyDef)
				})
				r.Route("/model-providers", func(r chi.Router) {
					r.Get("/", h.ListWSModelProviders)
					r.Post("/", h.CreateWSModelProvider)
					r.Get("/effective", h.ListWSEffectiveModelProviders)
					r.Route("/{providerId}/key-override", func(r chi.Router) {
						r.Put("/", h.PutWSKeyOverride)
						r.Delete("/", h.DeleteWSKeyOverride)
					})
				})
				r.Route("/repos", func(r chi.Router) {
					r.Get("/", h.ListWSRepos)
					r.Post("/", h.CreateWSRepo)
				})
				r.Route("/agents", func(r chi.Router) {
					r.Get("/", h.ListWSAgents)
					r.Post("/", h.CreateWSAgent)
				})
				r.Route("/approvals", func(r chi.Router) {
					r.Get("/", h.ListWSApprovals)
				})
				r.Route("/skills", func(r chi.Router) {
					r.Get("/", h.ListWSSkills)
					r.Post("/", h.CreateWSSkill)
				})
				r.Route("/members", func(r chi.Router) {
					r.Get("/", h.ListWSMembers)
					r.Post("/", h.AddWSMember)
					r.Patch("/{userId}", h.PatchWSMember)
					r.Delete("/{userId}", h.RemoveWSMember)
				})
				r.Route("/teams", func(r chi.Router) {
					r.Get("/", h.ListTeams)
					r.Post("/", h.CreateTeam)
				})
				r.Route("/sso-bindings", func(r chi.Router) {
					r.Get("/", h.ListSsoBindings)
					r.Post("/", h.AddSsoBinding)
					r.Delete("/{id}", h.DeleteSsoBinding)
				})
			})

			r.Route("/me", func(r chi.Router) {
				r.Get("/", h.Me)
				r.Patch("/", h.PatchMyPreferences)
				r.Route("/agents", func(r chi.Router) {
					r.Get("/", h.ListPersonalAgents)
					r.Post("/", h.CreatePersonalAgent)
				})
				r.Route("/skills", func(r chi.Router) {
					r.Get("/", h.ListPersonalSkills)
					r.Post("/", h.CreatePersonalSkill)
				})
				r.Route("/secrets", func(r chi.Router) {
					r.Get("/", h.ListMySecrets)
					r.Post("/", h.CreateMySecret)
					r.Delete("/{kind}", h.DeleteMySecret)
				})
				r.Route("/model-providers", func(r chi.Router) {
					r.Get("/", h.ListMyModelProviders)
					r.Post("/", h.CreateMyModelProvider)
					r.Get("/effective", h.ListMyEffectiveModelProviders)
					r.Route("/{providerId}/key-override", func(r chi.Router) {
						r.Put("/", h.PutMyKeyOverride)
						r.Delete("/", h.DeleteMyKeyOverride)
					})
				})
				r.Route("/vscode-profile", func(r chi.Router) {
					r.Get("/", h.GetMyVSCodeProfile)
					r.Put("/", h.PutMyVSCodeProfile)
				})
			})

			r.Route("/policy-definitions/{id}", func(r chi.Router) {
				r.Get("/", h.GetPolicyDef)
				r.Patch("/", h.PatchPolicyDef)
				r.Delete("/", h.DeletePolicyDef)
				r.Get("/stages", h.ListDefBundleStages)
				r.Route("/stages/{stage}", func(r chi.Router) {
					r.Put("/", h.UpsertBundleStageRule)
					r.Delete("/", h.DeleteBundleStageRule)
				})
			})

			r.Route("/model-providers/{id}", func(r chi.Router) {
				r.Get("/", h.GetModelProvider)
				r.Patch("/", h.PatchModelProvider)
				r.Put("/models", h.PutModelProviderModels)
				r.Post("/models/discover", h.DiscoverModelProviderModels)
				r.Delete("/", h.DeleteModelProvider)
			})

			r.Route("/repos/{id}", func(r chi.Router) {
				r.Get("/", h.GetRepo)
				r.Patch("/", h.PatchRepo)
				r.Delete("/", h.DeleteRepo)
			})

			r.Route("/approvals/{id}", func(r chi.Router) {
				r.Post("/{action}", h.DecideApproval)
			})

			r.Route("/agents/{id}", func(r chi.Router) {
				r.Get("/", h.GetAgent)
				r.Patch("/", h.PatchAgent)
				r.Delete("/", h.DeleteAgent)
				r.Route("/skills", func(r chi.Router) {
					r.Get("/", h.ListAgentSkills)
					r.Post("/", h.AttachSkill)
					r.Delete("/{skillId}", h.DetachSkill)
				})
			})

			r.Route("/skills/{id}", func(r chi.Router) {
				r.Get("/", h.GetSkill)
				r.Patch("/", h.PatchSkill)
				r.Post("/archive", h.ArchiveSkill)
				r.Delete("/", h.DeleteSkill)
			})

			r.Route("/projects/{id}", func(r chi.Router) {
				r.Get("/", h.GetProject)
				r.Patch("/", h.PatchProject)
				r.Delete("/", h.DeleteProject)
				r.Route("/members", func(r chi.Router) {
					r.Get("/", h.ListProjectMembers)
					r.Post("/", h.AddProjectMember)
					r.Patch("/{userId}", h.PatchProjectMember)
					r.Delete("/{userId}", h.RemoveProjectMember)
				})
				r.Route("/model-providers", func(r chi.Router) {
					r.Get("/", h.ListProjectModelProviders)
					r.Post("/", h.CreateProjectModelProvider)
					r.Get("/effective", h.ListProjectEffectiveModelProviders)
					r.Route("/{providerId}/key-override", func(r chi.Router) {
						r.Put("/", h.PutProjectKeyOverride)
						r.Delete("/", h.DeleteProjectKeyOverride)
					})
				})
				// Git credentials (M3): links from the project to the
				// workspace repo registry, with per-link encrypted token
				// overrides. Reads need a visible project; the options
				// listing and every mutation need maintainer or ws admin.
				r.Route("/repos", func(r chi.Router) {
					r.Get("/", h.ListProjectRepos)
					r.Get("/options", h.ListProjectRepoOptions)
					r.Post("/", h.LinkProjectRepo)
					r.Delete("/{repoId}", h.UnlinkProjectRepo)
					r.Put("/{repoId}/token", h.SetProjectRepoToken)
					r.Delete("/{repoId}/token", h.ClearProjectRepoToken)
				})
				r.Route("/policy-definitions/{pldId}", func(r chi.Router) {
					r.Route("/stages", func(r chi.Router) {
						r.Get("/", h.ListResolvedStages)
					})
					r.Route("/stages/{stage}", func(r chi.Router) {
						r.Put("/", h.UpsertProjectStageRule)
						r.Delete("/", h.DeleteProjectStageRule)
					})
				})
				r.Route("/seeds", func(r chi.Router) {
					r.Get("/", h.ListSeeds)
					r.Post("/", h.CreateSeed)
					r.Route("/{seedId}", func(r chi.Router) {
						r.Get("/", h.GetSeed)
						r.Patch("/", h.PatchSeed)
						r.Delete("/", h.DeleteSeed)
						r.Post("/stage", h.StageSeed)
						r.Post("/stop", h.StopSeed)
						r.Post("/close", h.CloseSeed)
						r.Post("/retry", h.RetrySeed)
						// Timeline reads (S8): runs of the seed, then the
						// per-run event stream and approval history.
						r.Route("/runs", func(r chi.Router) {
							r.Get("/", h.ListSeedRuns)
							r.Route("/{runId}", func(r chi.Router) {
								r.Get("/events", h.ListRunEvents)
								r.Get("/approvals", h.ListRunApprovals)
							})
						})
						r.Route("/tasks", func(r chi.Router) {
							r.Get("/", h.ListSeedTasks)
							r.Post("/", h.CreateSeedTask)
							r.Route("/{taskId}", func(r chi.Router) {
								r.Patch("/", h.PatchSeedTask)
								r.Delete("/", h.DeleteSeedTask)
							})
						})
					})
				})
				// Agent sessions (S11): project-anchored but owner-only —
				// the handlers scope every call by the actor, so a foreign
				// session 404s even for a project maintainer.
				r.Route("/agent-sessions", func(r chi.Router) {
					r.Get("/", h.ListAgentSessions)
					r.Post("/", h.CreateAgentSession)
					r.Route("/{sessionId}", func(r chi.Router) {
						r.Get("/", h.GetAgentSession)
						r.Patch("/", h.PatchAgentSession)
						r.Delete("/", h.DeleteAgentSession)
						r.Post("/start", h.StartAgentSession)
						r.Post("/stop", h.StopAgentSession)
						r.Post("/open-ide", h.OpenIDE)
						// S11b: the owner's workspace files and push-to-seed.
						// Reads need ownership alone; the mutating routes also
						// require a project edit role, so a viewer can look at
						// a workspace they own but never change or push it.
						r.Route("/files", func(r chi.Router) {
							r.Get("/", h.ListSessionFiles)
							r.Get("/content", h.ReadSessionFile)
							r.Put("/", h.WriteSessionFile)
							r.Delete("/", h.DeleteSessionFile)
							r.Post("/discard", h.DiscardSessionFiles)
						})
						r.Post("/push/draft", h.CaptureSessionDraft)
						r.Post("/push", h.PushSessionSeed)
					})
				})
			})

			r.Route("/teams/{id}", func(r chi.Router) {
				r.Get("/", h.GetTeam)
				r.Patch("/", h.PatchTeam)
				r.Delete("/", h.DeleteTeam)
				r.Route("/members", func(r chi.Router) {
					r.Get("/", h.ListTeamMembers)
					r.Post("/", h.AddTeamMember)
					r.Patch("/{userId}", h.PatchTeamMember)
					r.Delete("/{userId}", h.RemoveTeamMember)
				})
			})
		})
	})
	return r
}
