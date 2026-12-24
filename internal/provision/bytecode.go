package provision

import (
	"archive/zip"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const javaClassMagic = 0xCAFEBABE

// maxClassEntryBytes bounds how much of one class entry is inspected.
var maxClassEntryBytes int64 = 64 << 20

// RequiredJavaMajor is the Java major an instance needs to run serverJar: at
// least minimum, raised to the jar's bytecode floor (class major - 44). It is
// the instance's own Java, independent of which JDKs happen to be installed.
func RequiredJavaMajor(serverJar string, minimum int) int {
	if minimum <= 0 {
		minimum = 21
	}
	if max, err := MaxClassMajor(serverJar); err == nil && max-44 > minimum {
		return max - 44
	}
	return minimum
}

// Compatible reports whether a class-file major version runs on a runtime.
// Java N supports majors up to N+44 (Java 21 -> 65, Java 25 -> 69).
func Compatible(classMajor, runtimeMajor int) bool {
	if classMajor <= 0 || runtimeMajor <= 0 {
		return false
	}
	return classMajor <= runtimeMajor+44
}

func readClassMajor(r io.Reader) (int, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, fmt.Errorf("read class header: %w", err)
	}
	if binary.BigEndian.Uint32(hdr[0:4]) != javaClassMagic {
		return 0, fmt.Errorf("invalid class magic")
	}
	return int(binary.BigEndian.Uint16(hdr[6:8])), nil
}

func classMajorOf(f *zip.File) (int, error) {
	if f.Flags&0x1 != 0 {
		return 0, fmt.Errorf("encrypted entry %q is not supported", f.Name)
	}
	if int64(f.UncompressedSize64) > maxClassEntryBytes {
		return 0, fmt.Errorf("class entry %q too large (%d bytes)", f.Name, f.UncompressedSize64)
	}
	rc, err := f.Open()
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	major, err := readClassMajor(io.LimitReader(rc, maxClassEntryBytes))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", f.Name, err)
	}
	return major, nil
}

func isClassEntry(name string) bool {
	return strings.HasSuffix(name, ".class") && !strings.HasSuffix(name, "module-info.class")
}

// MaxClassMajor is the version-independent upper bound: the highest class
// major over every .class entry, including multi-release overrides.
// Nested jars are not opened - they are plain resources.
func MaxClassMajor(jarPath string) (int, error) {
	zr, err := zip.OpenReader(jarPath)
	if err != nil {
		return 0, err
	}
	defer zr.Close()
	max, count := 0, 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !isClassEntry(f.Name) {
			continue
		}
		major, err := classMajorOf(f)
		if err != nil {
			return 0, err
		}
		count++
		if major > max {
			max = major
		}
	}
	if count == 0 {
		return 0, fmt.Errorf("no class files found in %s", jarPath)
	}
	return max, nil
}

// EffectiveMaxClassMajor computes the highest class major a JVM of
// runtimeMajor would actually load from the jar: base entries overridden by
// META-INF/versions/M/ entries with M <= runtimeMajor, and only when the
// manifest declares Multi-Release: true (otherwise versioned entries are
// plain resources).
func EffectiveMaxClassMajor(jarPath string, runtimeMajor int) (int, error) {
	zr, err := zip.OpenReader(jarPath)
	if err != nil {
		return 0, err
	}
	defer zr.Close()

	multi := manifestHasMultiRelease(&zr.Reader)

	type chosen struct {
		f *zip.File
		v int
	}
	effective := map[string]chosen{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := f.Name
		if strings.HasPrefix(name, "META-INF/versions/") {
			if !multi {
				continue // plain resource when the jar is not multi-release
			}
			rest := strings.TrimPrefix(name, "META-INF/versions/")
			verStr, real, ok := strings.Cut(rest, "/")
			if !ok || !isClassEntry(real) {
				continue
			}
			v, err := strconv.Atoi(verStr)
			if err != nil || v > runtimeMajor {
				continue
			}
			if cur, ok := effective[real]; !ok || v > cur.v {
				effective[real] = chosen{f, v}
			}
			continue
		}
		if isClassEntry(name) {
			if cur, ok := effective[name]; !ok || cur.v == 0 {
				effective[name] = chosen{f, 0}
			}
		}
	}
	if len(effective) == 0 {
		return 0, fmt.Errorf("no class files found in %s", jarPath)
	}
	max := 0
	for _, c := range effective {
		major, err := classMajorOf(c.f)
		if err != nil {
			return 0, err
		}
		if major > max {
			max = major
		}
	}
	return max, nil
}

func manifestHasMultiRelease(zr *zip.Reader) bool {
	for _, f := range zr.File {
		if !strings.EqualFold(f.Name, "META-INF/MANIFEST.MF") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return false
		}
		b, err := io.ReadAll(io.LimitReader(rc, 1<<20))
		rc.Close()
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.EqualFold(strings.TrimSpace(line), "Multi-Release: true") {
				return true
			}
		}
		return false
	}
	return false
}
