package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/filebrowser/filebrowser/v2/files"
	fbhttp "github.com/filebrowser/filebrowser/v2/http"
	"github.com/filebrowser/filebrowser/v2/objectstore"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func init() {
	command := &cobra.Command{Use: "object-storage", Short: "Offline object namespace configuration, portable export and import (stop the service first)"}
	configure := &cobra.Command{Use: "configure", Short: "Configure the optional object backend without starting the server", RunE: withViperAndStore(func(cmd *cobra.Command, _ []string, _ *viper.Viper, st *store) error {
		set, e := st.Settings.Get()
		if e != nil {
			return e
		}
		cfg := set.ObjectStorage.Effective()
		for name, target := range map[string]*string{"endpoint": &cfg.Endpoint, "bucket": &cfg.Bucket, "prefix": &cfg.Prefix, "region": &cfg.Region, "access-key-env": &cfg.AccessKeyEnv, "secret-key-env": &cfg.SecretKeyEnv, "session-token-env": &cfg.SessionTokenEnv} {
			if cmd.Flags().Changed(name) {
				*target, _ = cmd.Flags().GetString(name)
			}
		}
		if cmd.Flags().Changed("enabled") {
			cfg.Enabled, _ = cmd.Flags().GetBool("enabled")
		}
		if cmd.Flags().Changed("allow-http") {
			cfg.AllowHTTP, _ = cmd.Flags().GetBool("allow-http")
		}
		if e = cfg.Validate(); e != nil {
			return e
		}
		set.ObjectStorage = cfg
		if e = st.Settings.Save(set); e != nil {
			return e
		}
		fmt.Println("Object settings saved. Prepare a separate empty service root and credential environment before restarting.")
		return nil
	}, storeOptions{})}
	for _, name := range []string{"endpoint", "bucket", "prefix", "region", "access-key-env", "secret-key-env", "session-token-env"} {
		configure.Flags().String(name, "", "saved object configuration")
	}
	configure.Flags().Bool("enabled", false, "enable the object backend on the next server start")
	configure.Flags().Bool("allow-http", false, "allow a trusted HTTP object endpoint")
	export := &cobra.Command{Use: "export", Short: "Export namespace and all payloads to a portable tar archive", RunE: withViperAndStore(func(cmd *cobra.Command, _ []string, v *viper.Viper, st *store) error {
		output, _ := cmd.Flags().GetString("output")
		if output == "" {
			return errors.New("--output is required")
		}
		output, e := filepath.Abs(output)
		if e != nil {
			return e
		}
		set, e := st.Settings.Get()
		if e != nil {
			return e
		}
		if !set.ObjectStorage.Enabled {
			return errors.New("object storage is disabled")
		}
		server, e := getServerSettings(v, st.Storage)
		if e != nil {
			return e
		}
		server.Root, e = filepath.Abs(server.Root)
		if e != nil {
			return e
		}
		database, e := filepath.Abs(v.GetString("database"))
		if e != nil {
			return e
		}
		backend, e := objectstore.Open(context.Background(), set.ObjectStorage, database+".objects.db", server.Root)
		if e != nil {
			return e
		}
		defer backend.Close()
		unregister := files.RegisterBackend(server.Root, backend)
		defer unregister()
		if _, e = os.Stat(database + ".uploads.db"); e == nil {
			manager, e := fbhttp.NewUploadManager(database+".uploads.db", st.Storage, server, false)
			if e != nil {
				return e
			}
			if e = manager.PrepareObjectBackup(); e != nil {
				manager.Close()
				return e
			}
			manager.Close()
		} else if !os.IsNotExist(e) {
			return e
		}
		if e = backend.Export(cmd.Context(), output); e != nil {
			return e
		}
		fmt.Println("Portable object payload export verified:", output)
		return nil
	}, storeOptions{})}
	export.Flags().String("output", "", "new portable tar archive path")
	importCommand := &cobra.Command{Use: "import", Short: "Restore a portable object export to the configured private bucket/prefix", RunE: withViperAndStore(func(cmd *cobra.Command, _ []string, v *viper.Viper, st *store) error {
		archive, _ := cmd.Flags().GetString("archive")
		if archive == "" {
			return errors.New("--archive is required")
		}
		set, e := st.Settings.Get()
		if e != nil {
			return e
		}
		if !set.ObjectStorage.Enabled {
			return errors.New("configure and enable an isolated destination object backend first")
		}
		server, e := getServerSettings(v, st.Storage)
		if e != nil {
			return e
		}
		root, e := filepath.Abs(server.Root)
		if e != nil {
			return e
		}
		database, e := filepath.Abs(v.GetString("database"))
		if e != nil {
			return e
		}
		if e = objectstore.ValidateMountRoot(root); e != nil {
			return e
		}
		if e = objectstore.Import(cmd.Context(), set.ObjectStorage, database+".objects.db", root, archive); e != nil {
			return e
		}
		fmt.Println("Object payloads and namespace restored. The service remains stopped.")
		return nil
	}, storeOptions{})}
	importCommand.Flags().String("archive", "", "portable object tar archive")
	status := &cobra.Command{Use: "status", RunE: withViperAndStore(func(_ *cobra.Command, _ []string, _ *viper.Viper, st *store) error {
		set, e := st.Settings.Get()
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(set.ObjectStorage.Effective())
	}, storeOptions{})}
	command.AddCommand(configure, export, importCommand, status)
	rootCmd.AddCommand(command)
}
