package libc

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGetNewlibESP32Config_LibConfig(t *testing.T) {
	config := GetNewlibESP32Config()

	// Test basic configuration fields
	expectedName := "newlib-esp32"
	if config.Name != expectedName {
		t.Errorf("Expected Name '%s', got '%s'", expectedName, config.Name)
	}

	expectedVersion := "esp-4.3.0_20250211-patch7"
	if config.Version != expectedVersion {
		t.Errorf("Expected Version '%s', got '%s'", expectedVersion, config.Version)
	}

	expectedUrl := "https://github.com/goplus/newlib/archive/refs/tags/esp-4.3.0_20250211-patch7.tar.gz"
	if config.Url != expectedUrl {
		t.Errorf("Expected Url '%s', got '%s'", expectedUrl, config.Url)
	}

	expectedArchiveSrcDir := "newlib-esp-4.3.0_20250211-patch7"
	if config.ResourceSubDir != expectedArchiveSrcDir {
		t.Errorf("Expected ResourceSubDir '%s', got '%s'", expectedArchiveSrcDir, config.ResourceSubDir)
	}

	// Test String() method
	expectedString := "newlib-esp32-esp-4.3.0_20250211-patch7"
	if config.String() != expectedString {
		t.Errorf("Expected String() '%s', got '%s'", expectedString, config.String())
	}
}

func TestGetNewlibESP32ConfigRISCV(t *testing.T) {
	baseDir := filepath.FromSlash("/test/base")
	target := "riscv32-unknown-elf"

	config := getNewlibESP32ConfigRISCV(baseDir, target)

	// Test LibcCFlags
	libcDir := filepath.Join(baseDir, "newlib", "libc")
	expectedCFlags := []string{
		"-isystem" + filepath.Join(libcDir, "include"),
		"-I" + filepath.Join(baseDir, "newlib"),
		"-I" + libcDir,
	}
	if len(config.ExportCFlags) != len(expectedCFlags) {
		t.Errorf("Expected %d LibcCFlags, got %d", len(expectedCFlags), len(config.ExportCFlags))
	} else {
		for i, expected := range expectedCFlags {
			if config.ExportCFlags[i] != expected {
				t.Errorf("ExportCFlags[%d] mismatch. Expected '%s', got '%s'", i, expected, config.ExportCFlags[i])
			}
		}
	}
	// Test Groups configuration
	if len(config.Groups) != 6 {
		t.Errorf("Expected 6 groups, got %d", len(config.Groups))
	} else {
		// Group 0: libsemihost
		group0 := config.Groups[0]
		expectedOutput0 := "libsemihost-" + target + ".a"
		if group0.OutputFileName != expectedOutput0 {
			t.Errorf("Group0 OutputFileName expected '%s', got '%s'", expectedOutput0, group0.OutputFileName)
		}

		// Check sample files in group0
		sampleFiles0 := []string{
			filepath.Join(baseDir, "libgloss", "riscv", "semihost-sys_exit.c"),
		}
		for _, sample := range sampleFiles0 {
			found := false
			for _, file := range group0.Files {
				if file == sample {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected file '%s' not found in group0 files", sample)
			}
		}

		// Group 1: libcrt0
		group1 := config.Groups[1]
		expectedOutput1 := "libcrt0-" + target + ".a"
		if group1.OutputFileName != expectedOutput1 {
			t.Errorf("Group1 OutputFileName expected '%s', got '%s'", expectedOutput1, group1.OutputFileName)
		}

		// Check sample files in group1
		sampleFiles1 := []string{
			filepath.Join(baseDir, "libgloss", "riscv", "esp", "esp_board.c"),
			filepath.Join(baseDir, "libgloss", "riscv", "esp", "crt1-board.S"),
		}
		for _, sample := range sampleFiles1 {
			found := false
			for _, file := range group1.Files {
				if file == sample {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected file '%s' not found in group1 files", sample)
			}
		}

		// Group 2: libgloss
		group2 := config.Groups[2]
		expectedOutput2 := "libgloss-" + target + ".a"
		if group2.OutputFileName != expectedOutput2 {
			t.Errorf("Group2 OutputFileName expected '%s', got '%s'", expectedOutput2, group2.OutputFileName)
		}

		// Check sample files in group2
		sampleFiles2 := []string{
			filepath.Join(baseDir, "libgloss", "libnosys", "close.c"),
			filepath.Join(baseDir, "libgloss", "libnosys", "sbrk.c"),
		}
		for _, sample := range sampleFiles2 {
			found := false
			for _, file := range group2.Files {
				if file == sample {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected file '%s' not found in group2 files", sample)
			}
		}

		// Group 3: libc
		group3 := config.Groups[3]
		expectedOutput3 := "libc-" + target + ".a"
		if group3.OutputFileName != expectedOutput3 {
			t.Errorf("Group3 OutputFileName expected '%s', got '%s'", expectedOutput3, group3.OutputFileName)
		}

		// Check sample files in group3
		sampleFiles3 := []string{
			filepath.Join(libcDir, "string", "memcpy.c"),
			filepath.Join(libcDir, "stdlib", "malloc.c"),
		}
		for _, sample := range sampleFiles3 {
			found := false
			for _, file := range group3.Files {
				if file == sample {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected file '%s' not found in group3 files", sample)
			}
		}

		// Test CFlags for group3 (libc)
		expectedCFlagsGroup3 := []string{
			"-DHAVE_CONFIG_H",
			"-D_LIBC",
			"-DHAVE_NANOSLEEP",
			"-D__NO_SYSCALLS__",
			// ... (other expected flags)
		}
		for _, expectedFlag := range expectedCFlagsGroup3 {
			found := false
			for _, flag := range group3.CFlags {
				if flag == expectedFlag {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected flag '%s' not found in group3 CFlags", expectedFlag)
			}
		}

		// Test LDFlags and CCFlags
		if len(group0.LDFlags) == 0 {
			t.Error("Expected non-empty LDFlags in group0")
		}
		if len(group0.CCFlags) == 0 {
			t.Error("Expected non-empty CCFlags in group0")
		}

		// Group 4: libm (extra flags)
		group4 := config.Groups[4]
		expectedOutput4 := "libm-fbuiltin_fno_math_errno-" + target + ".a"
		if group4.OutputFileName != expectedOutput4 {
			t.Errorf("Group4 OutputFileName expected '%s', got '%s'", expectedOutput4, group4.OutputFileName)
		}
		sampleFiles4 := []string{
			filepath.Join(baseDir, "newlib", "libm", "common", "s_fpclassify.c"),
			filepath.Join(baseDir, "newlib", "libm", "common", "sf_fpclassify.c"),
		}
		for _, sample := range sampleFiles4 {
			found := false
			for _, file := range group4.Files {
				if file == sample {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected file '%s' not found in group4 files", sample)
			}
		}
		if !slices.Contains(group4.CFlags, "-fbuiltin") {
			t.Errorf("Expected group4 CFlags to contain -fbuiltin")
		}
		if !slices.Contains(group4.CFlags, "-fno-math-errno") {
			t.Errorf("Expected group4 CFlags to contain -fno-math-errno")
		}
		if slices.Contains(group4.LDFlags, "-u") || slices.Contains(group4.LDFlags, "_printf_float") {
			t.Errorf("Expected group4 LDFlags not to contain -u/_printf_float; this is configured by external target ldflags")
		}

		// Group 5: libm (default flags)
		group5 := config.Groups[5]
		expectedOutput5 := "libm-default-" + target + ".a"
		if group5.OutputFileName != expectedOutput5 {
			t.Errorf("Group5 OutputFileName expected '%s', got '%s'", expectedOutput5, group5.OutputFileName)
		}
		if slices.Contains(group5.CFlags, "-fbuiltin") {
			t.Errorf("Expected group5 CFlags not to contain -fbuiltin")
		}
		if slices.Contains(group5.CFlags, "-fno-math-errno") {
			t.Errorf("Expected group5 CFlags not to contain -fno-math-errno")
		}
		if slices.Contains(group5.LDFlags, "-u") || slices.Contains(group5.LDFlags, "_printf_float") {
			t.Errorf("Expected group5 LDFlags not to contain -u/_printf_float; this is configured by external target ldflags")
		}

		totalLibmFiles := len(group4.Files) + len(group5.Files)
		if totalLibmFiles != 410 {
			t.Errorf("Expected 410 libm files from riscv32-esp-elf build list, got %d", totalLibmFiles)
		}

		// libm list should follow the riscv32-esp-elf build selection and
		// must not include stale mathfp/legacy entries.
		allLibmFiles := append(append([]string{}, group4.Files...), group5.Files...)
		for _, disallow := range []string{
			filepath.Join(baseDir, "newlib", "libm", "mathfp", "s_sqrt.c"),
			filepath.Join(baseDir, "newlib", "libm", "common", "isgreater.c"),
			filepath.Join(baseDir, "newlib", "libm", "fenv", "fenv_stub.c"),
		} {
			for _, file := range allLibmFiles {
				if file == disallow {
					t.Errorf("Unexpected file '%s' found in group4 files", disallow)
				}
			}
		}
	}
}

func TestGetNewlibESP32ConfigXtensa(t *testing.T) {
	baseDir := filepath.FromSlash("/test/base")
	target := "xtensa-esp32-elf"

	config := getNewlibESP32ConfigXtensa(baseDir, target)

	// Test LibcCFlags
	libcDir := filepath.Join(baseDir, "newlib", "libc")
	expectedCFlags := []string{
		"-I" + filepath.Join(libcDir, "include"),
		"-I" + filepath.Join(baseDir, "newlib"),
		"-I" + libcDir,
	}
	if len(config.ExportCFlags) != len(expectedCFlags) {
		t.Errorf("Expected %d LibcCFlags, got %d", len(expectedCFlags), len(config.ExportCFlags))
	} else {
		for i, expected := range expectedCFlags {
			if config.ExportCFlags[i] != expected {
				t.Errorf("ExportCFlags[%d] mismatch. Expected '%s', got '%s'", i, expected, config.ExportCFlags[i])
			}
		}
	}

	// Test Groups configuration
	if len(config.Groups) != 3 {
		t.Errorf("Expected 2 groups, got %d", len(config.Groups))
	} else {
		// Group 0: libcrt0
		group0 := config.Groups[0]
		expectedOutput0 := "libcrt0-" + target + ".a"
		if group0.OutputFileName != expectedOutput0 {
			t.Errorf("Group0 OutputFileName expected '%s', got '%s'", expectedOutput0, group0.OutputFileName)
		}

		// Check sample files in group0
		sampleFiles0 := []string{
			filepath.Join(baseDir, "libgloss", "xtensa", "clibrary_init.c"),
			filepath.Join(baseDir, "libgloss", "xtensa", "crt1-boards.S"),
		}
		for _, sample := range sampleFiles0 {
			found := false
			for _, file := range group0.Files {
				if file == sample {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected file '%s' not found in group0 files", sample)
			}
		}

		// Group 1: libgloss + libc
		group1 := config.Groups[1]
		expectedOutput1 := "libgloss-" + target + ".a"
		if group1.OutputFileName != expectedOutput1 {
			t.Errorf("Group1 OutputFileName expected '%s', got '%s'", expectedOutput1, group1.OutputFileName)
		}

		// Check sample files in group1
		sampleFiles1 := []string{
			filepath.Join(baseDir, "libgloss", "libnosys", "close.c"),
		}
		for _, sample := range sampleFiles1 {
			found := false
			for _, file := range group1.Files {
				if file == sample {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected file '%s' not found in group1 files", sample)
			}
		}

		// Test CFlags for group1
		expectedCFlagsGroup1 := []string{
			"-D__NO_SYSCALLS__",
			"-D_NO_GETUT",
			"-DHAVE_CONFIG_H",
			"-D_LIBC",
			// ... (other expected flags)
		}
		for _, expectedFlag := range expectedCFlagsGroup1 {
			found := false
			for _, flag := range group1.CFlags {
				if flag == expectedFlag {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Expected flag '%s' not found in group1 CFlags", expectedFlag)
			}
		}

		// Test LDFlags and CCFlags
		if len(group0.LDFlags) == 0 {
			t.Error("Expected non-empty LDFlags in group0")
		}
		if len(group0.CCFlags) == 0 {
			t.Error("Expected non-empty CCFlags in group0")
		}
	}
}

func TestEdgeCases(t *testing.T) {
	t.Run("EmptyBaseDir_RISCV", func(t *testing.T) {
		config := getNewlibESP32ConfigRISCV("", "test-target")
		libcDir := filepath.Join("", "newlib", "libc")

		// Check that paths are constructed correctly
		expected := "-isystem" + filepath.Join(libcDir, "include")
		if config.ExportCFlags[0] != expected {
			t.Errorf("Expected LibcCFlags[0] to be '%s', got '%s'", expected, config.ExportCFlags[0])
		}
	})

	t.Run("EmptyTarget_RISCV", func(t *testing.T) {
		config := getNewlibESP32ConfigRISCV(filepath.FromSlash("/test/base"), "")

		// Check output file name formatting (first group is libsemihost)
		expectedOutput := "libsemihost-.a"
		if config.Groups[0].OutputFileName != expectedOutput {
			t.Errorf("Expected OutputFileName '%s', got '%s'", expectedOutput, config.Groups[0].OutputFileName)
		}
	})

	t.Run("EmptyBaseDir_Xtensa", func(t *testing.T) {
		config := getNewlibESP32ConfigXtensa("", "test-target")
		libcDir := filepath.Join("", "newlib", "libc")

		// Check that paths are constructed correctly
		expected := "-I" + filepath.Join(libcDir, "include")
		if config.ExportCFlags[0] != expected {
			t.Errorf("Expected LibcCFlags[0] to be '%s', got '%s'", expected, config.ExportCFlags[0])
		}
	})

	t.Run("EmptyTarget_Xtensa", func(t *testing.T) {
		config := getNewlibESP32ConfigXtensa(filepath.FromSlash("/test/base"), "")

		// Check output file name formatting
		expectedOutput := "libcrt0-.a"
		if config.Groups[0].OutputFileName != expectedOutput {
			t.Errorf("Expected OutputFileName '%s', got '%s'", expectedOutput, config.Groups[0].OutputFileName)
		}
	})
}

func TestGroupConfiguration(t *testing.T) {
	baseDir := filepath.FromSlash("/test/base")
	target := "test-target"

	t.Run("RISCV_GroupCount", func(t *testing.T) {
		config := getNewlibESP32ConfigRISCV(baseDir, target)
		if len(config.Groups) != 6 {
			t.Errorf("Expected 6 groups for RISCV, got %d", len(config.Groups))
		}
	})

	t.Run("Xtensa_GroupCount", func(t *testing.T) {
		config := getNewlibESP32ConfigXtensa(baseDir, target)
		if len(config.Groups) != 3 {
			t.Errorf("Expected 2 groups for Xtensa, got %d", len(config.Groups))
		}
	})

	t.Run("RISCV_GroupNames", func(t *testing.T) {
		config := getNewlibESP32ConfigRISCV(baseDir, target)
		expectedNames := []string{
			"libsemihost-" + target + ".a",
			"libcrt0-" + target + ".a",
			"libgloss-" + target + ".a",
			"libc-" + target + ".a",
			"libm-fbuiltin_fno_math_errno-" + target + ".a",
			"libm-default-" + target + ".a",
		}

		for i, group := range config.Groups {
			if group.OutputFileName != expectedNames[i] {
				t.Errorf("Group %d expected name '%s', got '%s'", i, expectedNames[i], group.OutputFileName)
			}
		}
	})

	t.Run("Xtensa_GroupNames", func(t *testing.T) {
		config := getNewlibESP32ConfigXtensa(baseDir, target)
		expectedNames := []string{
			"libcrt0-" + target + ".a",
			"libgloss-" + target + ".a",
		}

		for i, group := range config.Groups {
			if i >= len(expectedNames) {
				return
			}
			if group.OutputFileName != expectedNames[i] {
				t.Errorf("Group %d expected name '%s', got '%s'", i, expectedNames[i], group.OutputFileName)
			}
		}
	})
}

func TestCompilerFlags(t *testing.T) {
	baseDir := filepath.FromSlash("/test/base")
	target := "test-target"

	t.Run("RISCV_CFlags", func(t *testing.T) {
		config := getNewlibESP32ConfigRISCV(baseDir, target)
		group := config.Groups[3] // libc group (index 3: libsemihost=0, libcrt0=1, libgloss=2, libc=3)

		requiredFlags := []string{
			"-DHAVE_CONFIG_H",
			"-D_LIBC",
			"-D__NO_SYSCALLS__",
			"-isystem" + filepath.Join(baseDir, "newlib", "libc", "include"),
		}

		for _, flag := range requiredFlags {
			found := false
			for _, cflag := range group.CFlags {
				if cflag == flag {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Required flag '%s' not found in RISCV CFlags", flag)
			}
		}
	})

	t.Run("Xtensa_CFlags", func(t *testing.T) {
		config := getNewlibESP32ConfigXtensa(baseDir, target)
		group := config.Groups[1] // libgloss+libc group

		requiredFlags := []string{
			"-D__NO_SYSCALLS__",
			"-DHAVE_CONFIG_H",
			"-D_LIBC",
			"-isystem" + filepath.Join(baseDir, "newlib", "libc", "include"),
		}

		for _, flag := range requiredFlags {
			found := false
			for _, cflag := range group.CFlags {
				if cflag == flag {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("Required flag '%s' not found in Xtensa CFlags", flag)
			}
		}
	})

	t.Run("CommonFlags", func(t *testing.T) {
		configRISCV := getNewlibESP32ConfigRISCV(baseDir, target)
		configXtensa := getNewlibESP32ConfigXtensa(baseDir, target)

		// Test LDFlags
		expectedLDFlags := []string{
			"-nostdlib",
			"-ffunction-sections",
			"-fdata-sections",
		}

		for _, group := range configRISCV.Groups {
			for _, expected := range expectedLDFlags {
				found := false
				for _, flag := range group.LDFlags {
					if flag == expected {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("Required LDFlag '%s' not found in RISCV group", expected)
				}
			}
		}

		for _, group := range configXtensa.Groups {
			for _, expected := range expectedLDFlags {
				found := false
				for _, flag := range group.LDFlags {
					if flag == expected {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("Required LDFlag '%s' not found in Xtensa group", expected)
				}
			}
		}

		// Test CCFlags
		expectedCCFlags := []string{
			"-Oz",
			"-fno-builtin",
			"-ffreestanding",
		}

		for _, group := range configRISCV.Groups {
			for _, expected := range expectedCCFlags {
				found := false
				for _, flag := range group.CCFlags {
					if flag == expected {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("Required CCFlag '%s' not found in RISCV group", expected)
				}
			}
		}

		for _, group := range configXtensa.Groups {
			for _, expected := range expectedCCFlags {
				found := false
				for _, flag := range group.CCFlags {
					if flag == expected {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("Required CCFlag '%s' not found in Xtensa group", expected)
				}
			}
		}
	})
}

func TestGetNewlibESP32CompileConfigXtensaBoard(t *testing.T) {
	baseDir := filepath.FromSlash("/test/base")
	for _, tt := range []struct {
		mcpu  string
		board string
	}{
		{"esp32", "esp32"},
		{"esp32s3", "esp32s3"},
	} {
		t.Run(tt.mcpu, func(t *testing.T) {
			cfg := GetNewlibESP32CompileConfig(baseDir, "xtensa", tt.mcpu)
			if len(cfg.Groups) == 0 {
				t.Fatal("CompileConfig has no groups")
			}
			var files, flags []string
			for _, group := range cfg.Groups {
				files = append(files, group.Files...)
				flags = append(flags, group.CFlags...)
			}
			boardSource := filepath.Join(baseDir, "libgloss", "xtensa", "boards", tt.board, "board.c")
			if !slices.Contains(files, boardSource) {
				t.Errorf("board source %s missing from files", boardSource)
			}
			boardInclude := "-I" + filepath.Join(baseDir, "libgloss", "xtensa", "boards", tt.board, "include")
			if !slices.Contains(flags, boardInclude) {
				t.Errorf("board include %s missing from CFlags", boardInclude)
			}
			for _, file := range files {
				if strings.Contains(file, "boards/esp32/") && tt.board != "esp32" {
					t.Errorf("file %s uses the esp32 board directory", file)
				}
			}
		})
	}
}

func TestGetNewlibESP32ConfigRISCVLibmFenvInclude(t *testing.T) {
	baseDir := filepath.FromSlash("/test/base")
	cfg := getNewlibESP32ConfigRISCV(baseDir, "riscv32-esp-elf")
	want := "-I" + filepath.Join(baseDir, "newlib", "libc", "machine", "riscv")
	checked := 0
	for _, group := range cfg.Groups {
		if !strings.HasPrefix(group.OutputFileName, "libm-") {
			continue
		}
		checked++
		if !slices.Contains(group.CFlags, want) {
			t.Errorf("%s CFlags missing the RISC-V fenv include %s", group.OutputFileName, want)
		}
	}
	if checked == 0 {
		t.Fatal("no libm groups in the riscv32 newlib config")
	}
}
