package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/dengyie/mangohub/agent/netguard"
	"github.com/spf13/cobra"
)

func init() {
	netguardCmd := &cobra.Command{
		Use:   "netguard",
		Short: "Inspect or release local NetGuard kernel firewall isolation",
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Print current NetGuard isolation state as JSON",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := loadConfiguration(cmd); err != nil {
				return err
			}
			mgr, err := netguard.NewManager(netguard.InitConfig{
				Enabled:       true,
				SkipReconcile: true,
				StateFile:     flags.NetGuardStateFile,
			}, nil)
			if err != nil {
				return err
			}
			snap := mgr.Snapshot()
			raw, err := json.MarshalIndent(snap, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(raw))
			return nil
		},
	}

	releaseCmd := &cobra.Command{
		Use:   "release",
		Short: "Immediately release local NetGuard kernel firewall isolation",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := loadConfiguration(cmd); err != nil {
				return err
			}
			mgr, err := netguard.NewManager(netguard.InitConfig{
				Enabled:       true,
				SkipReconcile: true,
				StateFile:     flags.NetGuardStateFile,
			}, nil)
			if err != nil {
				return err
			}
			if err := mgr.Release("manual local CLI release"); err != nil {
				return err
			}
			snap := mgr.Snapshot()
			raw, err := json.MarshalIndent(snap, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(raw))
			return nil
		},
	}

	netguardCmd.AddCommand(statusCmd, releaseCmd)
	RootCmd.AddCommand(netguardCmd)
}
