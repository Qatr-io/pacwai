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
		r.Post("/auth/register", h.Register)
		r.Post("/auth/login", h.Login)

		r.Group(func(r chi.Router) {
			r.Use(h.auth.Middleware, h.loadActor)

			r.Post("/auth/logout", h.Logout)
			r.Get("/me", h.Me)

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
			})

			r.Route("/workspaces/{ref}", func(r chi.Router) {
				r.Get("/", h.GetWorkspace)
				r.Patch("/", h.PatchWorkspace)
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
