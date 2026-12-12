package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cheggaaa/pb/v3"
	"github.com/urfave/cli/v2"
	"go.elara.ws/itd/api"
	"go.elara.ws/itd/infinitime"
	"go.elara.ws/logger/log"
)

func fwUpgrade(c *cli.Context) error {
	resources := c.String("resources")
	if resources != "" {
		absRes, err := filepath.Abs(resources)
		if err != nil {
			return err
		}

		err = resLoadWithMode(c.Context, []string{absRes}, c.String("resources-mode"))
		if err != nil {
			log.Error("Resource loading has returned an error. This can happen if your current version of InfiniTime doesn't support BLE FS. Try updating without resource loading, and then load them after using the `itctl res load` command.").Send()
			return err
		}
	}

	start := time.Now()

	var upgType api.UpgradeType
	var files []string
	// Get relevant data struct
	if c.String("archive") != "" {
		// Get archive data struct
		upgType = api.UpgradeTypeArchive
		files = []string{c.String("archive")}
	} else if c.String("init-packet") != "" && c.String("firmware") != "" {
		// Get files data struct
		upgType = api.UpgradeTypeFiles
		files = []string{c.String("init-packet"), c.String("firmware")}
	} else {
		return cli.Exit("Upgrade command requires either archive or init packet and firmware.", 1)
	}

	progress, err := client.FirmwareUpgrade(c.Context, upgType, abs(files)...)
	if err != nil {
		return err
	}

	// Create progress bar template
	barTmpl := `{{counters . }} B {{bar . "|" "-" (cycle .) " " "|"}} {{percent . }} {{rtime . "%s"}}`
	// Start full bar at 0 total
	bar := pb.ProgressBarTemplate(barTmpl).Start(0)
	// Create new scanner of connection
	for event := range progress {
		if event.Err != nil {
			return event.Err
		}

		// Set total bytes in progress bar
		bar.SetTotal(event.Total)
		// Set amount of bytes received in progress bar
		bar.SetCurrent(int64(event.Received))
		// If transfer finished, break
		if int64(event.Sent) == event.Total {
			break
		}
	}
	// Finish progress bar
	bar.Finish()

	fmt.Printf("Transferred %d B in %s.\n", bar.Total(), time.Since(start))
	fmt.Println("Remember to validate the new firmware in the InfiniTime settings.")

	return nil
}

func fwVersion(c *cli.Context) error {
	version, err := client.Version(c.Context)
	if err != nil {
		return err
	}

	fmt.Println(version)
	return nil
}

func fwRecover(c *cli.Context) error {
	prn := c.Uint("prn")
	if prn == 0 || prn > 255 {
		return cli.Exit("Flag --prn must be between 1 and 255", 1)
	}
	packetDelay := c.Duration("packet-delay")
	if packetDelay < 0 {
		return cli.Exit("Flag --packet-delay must be non-negative", 1)
	}

	mac := strings.TrimSpace(c.String("mac"))
	if mac != "" {
		norm, err := infinitime.NormalizeMAC(mac)
		if err != nil {
			return err
		}
		mac = norm
	}

	var initData, fwData []byte
	if archive := c.String("archive"); archive != "" {
		absArchive, err := filepath.Abs(archive)
		if err != nil {
			return err
		}
		initData, fwData, err = infinitime.ExtractDFUArchive(absArchive)
		if err != nil {
			return err
		}
	} else if c.String("init-packet") != "" && c.String("firmware") != "" {
		initPath, err := filepath.Abs(c.String("init-packet"))
		if err != nil {
			return err
		}
		fwPath, err := filepath.Abs(c.String("firmware"))
		if err != nil {
			return err
		}
		initData, err = os.ReadFile(initPath)
		if err != nil {
			return err
		}
		fwData, err = os.ReadFile(fwPath)
		if err != nil {
			return err
		}
	} else {
		return cli.Exit("Recover command requires either --archive (-a) or both --init-packet (-i) and --firmware (-f).", 1)
	}

	// If itd is currently running, pause it (stopping reconnects and BlueZ auto-attach)
	// for the duration of recovery, and resume it once recovery finishes.
	if itdClient, err := api.New(c.String("socket-path")); err == nil {
		pauseCtx, pauseCancel := context.WithTimeout(c.Context, 10*time.Second)
		pauseErr := itdClient.Pause(pauseCtx)
		pauseCancel()
		if pauseErr != nil {
			_ = itdClient.Close()
			if strings.Contains(strings.ToLower(pauseErr.Error()), "unimplemented") {
				return fmt.Errorf("running itd daemon does not support Pause; stop itd first (e.g. systemctl --user stop itd) or restart itd with the updated binary")
			}
			return fmt.Errorf("failed to pause running itd daemon: %w", pauseErr)
		}
		log.Info("Paused running itd daemon for recovery DFU").Send()
		defer func() {
			resumeCtx, resumeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			if rErr := itdClient.Resume(resumeCtx); rErr != nil {
				log.Warn("Failed to resume itd daemon after recovery").Err(rErr).Send()
			} else {
				log.Info("Resumed itd daemon").Send()
			}
			resumeCancel()
			_ = itdClient.Close()
		}()
	}

	start := time.Now()
	barTmpl := `{{counters . }} B {{bar . "|" "-" (cycle .) " " "|"}} {{percent . }} {{rtime . "%s"}}`
	var bar *pb.ProgressBar
	finishBar := func() {
		if bar != nil {
			bar.Finish()
			bar = nil
		}
	}
	defer finishBar()

	res, err := infinitime.RecoverFirmware(c.Context, infinitime.RecoveryDFUOptions{
		Adapter:         c.String("adapter"),
		Address:         mac,
		InitPacket:      initData,
		FirmwareImage:   fwData,
		ReceiveInterval: uint8(prn),
		PacketDelay:     packetDelay,
		ScanTimeout:     c.Duration("scan-timeout"),
		StatusFunc: func(msg string) {
			finishBar()
			log.Info(msg).Send()
		},
		ProgressFunc: func(sent, received, total uint32) {
			if bar == nil {
				bar = pb.ProgressBarTemplate(barTmpl).Start(int(total))
			}
			bar.SetTotal(int64(total))
			bar.SetCurrent(int64(received))
			if sent >= total {
				finishBar()
			}
		},
	})
	if err != nil {
		return err
	}

	finishBar()
	fmt.Printf("Recovered %s: transferred %d B in %s.\n", res.Address, res.BytesTransferred, time.Since(start))
	fmt.Println("The watch should now reboot into the new firmware. Remember to validate it in InfiniTime settings.")
	return nil
}

func abs(paths []string) []string {
	for index, path := range paths {
		newPath, err := filepath.Abs(path)
		if err != nil {
			continue
		}
		paths[index] = newPath
	}
	return paths
}
