package infinitime

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
)

type dfuManifestFile struct {
	Manifest struct {
		Application *struct {
			BinFile string `json:"bin_file"`
			DatFile string `json:"dat_file"`
		} `json:"application"`
	} `json:"manifest"`
}

// ExtractDFUArchive reads the init packet (.dat) and firmware image (.bin) from a
// Nordic Legacy DFU .zip archive. If manifest.json is present and names the
// application dat_file/bin_file entries, those are used; otherwise it falls back
// to finding .dat and .bin entries by extension.
func ExtractDFUArchive(archivePath string) (initPacket, firmware []byte, err error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, nil, err
	}
	defer zr.Close()

	entries := make(map[string]*zip.File, len(zr.File))
	var manifestEntry *zip.File
	for _, f := range zr.File {
		clean := path.Clean(strings.TrimLeft(strings.ReplaceAll(f.Name, "\\", "/"), "/"))
		entries[clean] = f
		if clean == "manifest.json" || strings.EqualFold(path.Base(clean), "manifest.json") {
			if manifestEntry == nil || clean == "manifest.json" {
				manifestEntry = f
			}
		}
	}

	var datFile, binFile *zip.File
	if manifestEntry != nil {
		raw, err := readZipFile(manifestEntry)
		if err != nil {
			return nil, nil, fmt.Errorf("read manifest.json: %w", err)
		}
		var mf dfuManifestFile
		if err := json.Unmarshal(raw, &mf); err != nil {
			return nil, nil, fmt.Errorf("parse manifest.json: %w", err)
		}
		if app := mf.Manifest.Application; app != nil {
			if app.DatFile != "" {
				datFile = lookupZipEntry(entries, path.Dir(manifestEntry.Name), app.DatFile)
				if datFile == nil {
					return nil, nil, fmt.Errorf("manifest dat_file %q not found in archive", app.DatFile)
				}
			}
			if app.BinFile != "" {
				binFile = lookupZipEntry(entries, path.Dir(manifestEntry.Name), app.BinFile)
				if binFile == nil {
					return nil, nil, fmt.Errorf("manifest bin_file %q not found in archive", app.BinFile)
				}
			}
		}
	}

	if datFile == nil || binFile == nil {
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			switch strings.ToLower(filepath.Ext(f.Name)) {
			case ".dat":
				if datFile == nil {
					datFile = f
				}
			case ".bin":
				if binFile == nil {
					binFile = f
				}
			}
		}
	}

	if datFile == nil || binFile == nil {
		return nil, nil, errors.New("invalid dfu archive: missing .dat init packet or .bin firmware image")
	}

	initPacket, err = readZipFile(datFile)
	if err != nil {
		return nil, nil, fmt.Errorf("read init packet %q: %w", datFile.Name, err)
	}
	firmware, err = readZipFile(binFile)
	if err != nil {
		return nil, nil, fmt.Errorf("read firmware image %q: %w", binFile.Name, err)
	}

	if len(initPacket) == 0 {
		return nil, nil, errors.New("invalid dfu archive: init packet is empty")
	}
	if len(firmware) == 0 {
		return nil, nil, errors.New("invalid dfu archive: firmware image is empty")
	}

	return initPacket, firmware, nil
}

func lookupZipEntry(entries map[string]*zip.File, baseDir, target string) *zip.File {
	cleanTarget := path.Clean(strings.TrimLeft(strings.ReplaceAll(target, "\\", "/"), "/"))
	if f, ok := entries[cleanTarget]; ok {
		return f
	}
	if baseDir != "" && baseDir != "." {
		joined := path.Clean(path.Join(baseDir, cleanTarget))
		if f, ok := entries[joined]; ok {
			return f
		}
	}
	return nil
}

func readZipFile(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}
