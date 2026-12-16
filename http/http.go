package fbhttp

import (
	"io/fs"
	"net/http"
	"strings"

	"github.com/gorilla/mux"
	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
)

type modifyRequest struct {
	What            string   `json:"what"`             // Answer to: what data type?
	Which           []string `json:"which"`            // Answer to: which fields?
	CurrentPassword string   `json:"current_password"` // Answer to: user logged password
}

func NewHandler(
	imgSvc ImgService,
	fileCache FileCache,
	uploadCache *UploadManager,
	store *storage.Storage,
	server *settings.Server,
	assetsFs fs.FS,
) (http.Handler, error) {
	server.Clean()
	server.CaseInsensitiveFs = false
	if !files.IsVirtual(files.NewFs(afero.NewOsFs(), server.Root, false)) {
		server.CaseInsensitiveFs = files.CaseInsensitive(afero.NewOsFs(), server.Root)
	}

	var features *featureRuntime
	if uploadCache != nil {
		var err error
		features, err = newFeatureRuntime(uploadCache)
		if err != nil {
			return nil, err
		}
	}
	r := mux.NewRouter()
	index, static := getStaticHandlers(store, server, assetsFs)

	monkey := func(fn handleFunc, prefix string) http.Handler {
		return handle(fn, prefix, store, server, features)
	}

	r.HandleFunc("/health", healthHandler)
	r.PathPrefix("/static").Handler(static)
	r.NotFoundHandler = index

	api := r.PathPrefix("/api").Subrouter()
	api.Use(limitMetadata)

	tokenExpirationTime := server.GetTokenExpirationTime(DefaultTokenExpirationTime)
	api.Handle("/login", monkey(loginHandler(tokenExpirationTime), ""))
	api.Handle("/signup", monkey(signupHandler, ""))
	api.Handle("/renew", monkey(renewHandler(tokenExpirationTime), ""))

	api.Handle("/jobs", monkey(jobsListHandler, "")).Methods("GET")
	api.Handle("/jobs/{id}", monkey(jobControlHandler, "")).Methods("GET", "POST")
	api.Handle("/requests", monkey(requestsHandler, "")).Methods("GET", "POST")
	api.Handle("/requests/{id}", monkey(requestsHandler, "")).Methods("GET", "POST", "DELETE")
	api.Handle("/requests/public/{cap}", monkey(publicRequestInfo, "")).Methods("GET")
	api.PathPrefix("/requests/public/{cap}/uploads").HandlerFunc(tusOptionsHandler).Methods("OPTIONS")
	api.Handle("/requests/public/{cap}/uploads", monkey(publicRequestUpload, "")).Methods("POST")
	api.Handle("/requests/public/{cap}/uploads/{upload}", monkey(publicRequestUpload, "")).Methods("GET", "HEAD", "PATCH", "DELETE")
	api.Handle("/requests/public/{cap}/uploads/{upload}/{action}", monkey(publicRequestUpload, "")).Methods("POST")
	api.Handle("/security", monkey(securityHandler, "")).Methods("GET", "POST")
	api.Handle("/quarantine", monkey(retainedHandler("quarantine"), "")).Methods("GET")
	api.Handle("/quarantine/{id}", monkey(retainedHandler("quarantine"), "")).Methods("POST", "DELETE")
	api.Handle("/quarantine/{id}/rescan", monkey(quarantineRescanHandler, "")).Methods("POST")
	api.Handle("/tokens", monkey(tokensHandler, "")).Methods("GET", "POST")
	api.Handle("/tokens/{id}", monkey(tokensHandler, "")).Methods("DELETE")
	api.Handle("/catalog", monkey(catalogStatusHandler, "")).Methods("GET", "POST")
	api.Handle("/catalog/search", monkey(indexedSearchHandler, "")).Methods("GET")
	api.Handle("/marks", monkey(marksHandler, "")).Methods("GET", "PUT", "DELETE")
	api.Handle("/trash", monkey(retainedHandler("trash"), "")).Methods("GET")
	api.Handle("/trash/{id}", monkey(retainedHandler("trash"), "")).Methods("POST", "DELETE")
	api.Handle("/activity", monkey(activityHandler, "")).Methods("GET")
	api.Handle("/storage", monkey(storageDashboardHandler, "")).Methods("GET", "POST")
	api.Handle("/sessions", monkey(sessionsHandler, "")).Methods("GET", "DELETE")
	api.Handle("/integrations", monkey(integrationHealthHandler, "")).Methods("GET")
	api.Handle("/object-storage", monkey(objectStorageStatusHandler, "")).Methods("GET")
	api.Handle("/object-storage/test", monkey(objectStorageProbeHandler, "")).Methods("POST")
	api.Handle("/system", monkey(systemHandler, "")).Methods("GET")
	api.Handle("/diagnostics/{integration}", monkey(diagnosticsHandler, "")).Methods("GET", "POST")
	api.PathPrefix("/conflicts").Handler(monkey(conflictHandler, "/api/conflicts")).Methods("GET", "POST")
	api.PathPrefix("/history").Handler(monkey(historyHandler, "/api/history")).Methods("GET", "HEAD", "POST")
	api.PathPrefix("/text-preview").Handler(monkey(textPreviewHandler, "/api/text-preview")).Methods("GET")
	api.Handle("/downloads", monkey(downloadListHandler, "")).Methods("GET")
	api.Handle("/downloads/{id}", monkey(downloadRemoveHandler, "")).Methods("DELETE")
	api.Handle("/downloads", monkey(downloadPrepareHandler, "")).Methods("POST")
	api.Handle("/downloads/{id}", monkey(downloadArtifactHandler, "")).Methods("GET", "HEAD")
	users := api.PathPrefix("/users").Subrouter()
	users.Handle("", monkey(usersGetHandler, "")).Methods("GET")
	users.Handle("", monkey(userPostHandler, "")).Methods("POST")
	users.Handle("/{id:[0-9]+}", monkey(userPutHandler, "")).Methods("PUT")
	users.Handle("/{id:[0-9]+}", monkey(userGetHandler, "")).Methods("GET")
	users.Handle("/{id:[0-9]+}", monkey(userDeleteHandler, "")).Methods("DELETE")

	api.PathPrefix("/archive/resources").Handler(monkey(archiveResourceHandler, "/api/archive/resources")).Methods("GET")
	api.PathPrefix("/archive/raw").Handler(monkey(archiveRawHandler, "/api/archive/raw")).Methods("GET", "HEAD")
	api.PathPrefix("/archive/extract").Handler(monkey(archiveExtractHandler, "/api/archive/extract")).Methods("POST")
	api.Handle("/archive/create", monkey(archiveCreateHandler, "")).Methods("POST")
	api.PathPrefix("/archive/jobs").Handler(monkey(archiveCreateJobStatusHandler, "/api/archive/jobs")).Methods("GET")
	api.PathPrefix("/clamav/jobs").Handler(monkey(clamAVScanJobStatusHandler, "/api/clamav/jobs")).Methods("GET")
	api.PathPrefix("/clamav/scan").Handler(monkey(clamAVPathScanHandler, "/api/clamav/scan")).Methods("POST")
	api.Handle("/convertx/targets", monkey(convertXTargetsHandler, "")).Methods("GET")
	api.Handle("/convertx/convert", monkey(convertXConvertHandler, "")).Methods("POST")
	api.PathPrefix("/convertx/jobs").Handler(monkey(convertXConversionJobStatusHandler, "/api/convertx/jobs")).Methods("GET")

	api.PathPrefix("/resources/recursive").Handler(monkey(resourceGetRecursiveHandler, "/api/resources/recursive")).Methods("GET")
	api.PathPrefix("/resources").Handler(monkey(resourceGetHandler, "/api/resources")).Methods("GET")
	api.PathPrefix("/resources").Handler(monkey(resourceDeleteHandler(fileCache), "/api/resources")).Methods("DELETE")
	api.PathPrefix("/resources").Handler(monkey(resourcePostHandler(fileCache), "/api/resources")).Methods("POST")
	api.PathPrefix("/resources").Handler(monkey(resourcePutHandler, "/api/resources")).Methods("PUT")
	api.PathPrefix("/resources").Handler(monkey(resourcePatchHandler(fileCache), "/api/resources")).Methods("PATCH")

	api.PathPrefix("/tus").Handler(monkey(tusPostHandler(uploadCache), "/api/tus")).Methods("POST")
	api.PathPrefix("/tus").HandlerFunc(tusOptionsHandler).Methods("OPTIONS")
	api.Handle("/uploads", monkey(uploadListHandler(uploadCache), "")).Methods("GET")
	api.Handle("/uploads/", monkey(uploadListHandler(uploadCache), "")).Methods("GET")
	api.Handle("/uploads/{id}", monkey(tusHeadHandler(uploadCache), "/api/uploads")).Methods("HEAD")
	api.Handle("/uploads/{id}", monkey(tusPatchHandler(uploadCache), "/api/uploads")).Methods("PATCH")
	api.Handle("/uploads/{id}", monkey(tusDeleteHandler(uploadCache), "/api/uploads")).Methods("DELETE")
	api.Handle("/uploads/{id}", monkey(uploadStatusHandler(uploadCache), "/api/uploads")).Methods("GET")
	api.PathPrefix("/uploads").HandlerFunc(tusOptionsHandler).Methods("OPTIONS")
	for _, action := range []string{"pause", "resume", "retry"} {
		api.Handle("/uploads/{id}/"+action, monkey(uploadControlHandler(uploadCache, action), "/api/uploads")).Methods("POST")
	}
	api.PathPrefix("/tus").Handler(monkey(tusDeleteHandler(uploadCache), "/api/tus")).Methods("DELETE")

	api.PathPrefix("/usage").Handler(monkey(diskUsage, "/api/usage")).Methods("GET")

	api.Handle("/shares", monkey(shareListHandler, "")).Methods("GET")
	api.Handle("/share-config", monkey(erugoShareConfigHandler, "")).Methods("GET")
	api.Handle("/erugo/reverse-share", monkey(erugoReverseShareHandler, "")).Methods("POST")
	api.PathPrefix("/share").Handler(monkey(shareGetsHandler, "/api/share")).Methods("GET")
	api.PathPrefix("/share").Handler(monkey(sharePostHandler, "/api/share")).Methods("POST")
	api.PathPrefix("/share").Handler(monkey(shareDeleteHandler, "/api/share")).Methods("DELETE")

	api.Handle("/settings", monkey(settingsGetHandler, "")).Methods("GET")
	api.Handle("/settings", monkey(settingsPutHandler, "")).Methods("PUT")
	api.Handle("/settings/clamav/test", monkey(settingsClamAVTestHandler, "")).Methods("POST")
	api.Handle("/settings/convertx/test", monkey(settingsConvertXTestHandler, "")).Methods("POST")
	api.Handle("/settings/erugo/test", monkey(settingsErugoTestHandler, "")).Methods("POST")

	api.PathPrefix("/raw").Handler(monkey(rawHandler, "/api/raw")).Methods("GET", "HEAD")
	api.PathPrefix("/preview/{size}/{path:.*}").
		Handler(monkey(previewHandler(imgSvc, fileCache, server.EnableThumbnails, server.ResizePreview), "/api/preview")).Methods("GET")
	api.PathPrefix("/command").Handler(monkey(commandsHandler, "/api/command")).Methods("GET")
	api.PathPrefix("/search").Handler(monkey(searchHandler, "/api/search")).Methods("GET")
	api.PathPrefix("/subtitle").Handler(monkey(subtitleHandler, "/api/subtitle")).Methods("GET")

	api.Handle("/collabora/open", monkey(collaboraOpenHandler, "")).Methods("GET")
	api.Handle("/collabora/test", monkey(collaboraTestHandler, "")).Methods("POST")
	r.Handle("/wopi/files/{id}", monkey(wopiFileHandler, "")).Methods("GET", "POST")
	r.Handle("/wopi/files/{id}/contents", monkey(wopiFileContentsHandler, "")).Methods("GET", "POST")

	public := api.PathPrefix("/public").Subrouter()
	public.PathPrefix("/dl").Handler(monkey(publicDlHandler, "/api/public/dl/")).Methods("GET", "HEAD")
	public.PathPrefix("/share").Handler(monkey(publicShareHandler, "/api/public/share/")).Methods("GET")

	return browserSafety(stripPrefix(server.BaseURL, r)), nil
}

// Protect browser-initiated writes, including deployments that authenticate
// with a reverse proxy. Non-browser clients still require normal authorization.
func browserSafety(next http.Handler) http.Handler {
	protected := http.NewCrossOriginProtection().Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Content-Security-Policy", "frame-ancestors 'self'; base-uri 'self'; script-src 'none'")
		if strings.Contains(r.URL.Path, "/request/") || strings.Contains(r.URL.Path, "/requests/public/") || strings.Contains(r.URL.Path, "/share/") {
			h.Set("Cache-Control", "no-store")
		}
		protected.ServeHTTP(w, r)
	})
}

// Leave binary streams under their transfer limits. Bound the much smaller
// metadata payloads even when the sender does not supply a Content-Length.
func limitMetadata(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		streams := (r.Method == http.MethodPatch && (strings.HasPrefix(path, "/api/uploads/") || strings.HasPrefix(path, "/api/requests/public/"))) ||
			((r.Method == http.MethodPost || r.Method == http.MethodPut) && strings.HasPrefix(path, "/api/resources"))
		const maxMetadata = 2 << 20
		if !streams && r.Body != nil {
			if r.ContentLength > maxMetadata {
				http.Error(w, "metadata too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxMetadata)
		}
		next.ServeHTTP(w, r)
	})
}
