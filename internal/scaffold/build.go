package scaffold

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

// ImageBuild says how CI builds the app's container image.
type ImageBuild string

const (
	// BuildOwnDockerfile builds from a Dockerfile the project provides. It is
	// the default, and the only way init worked before it asked.
	BuildOwnDockerfile ImageBuild = "own-dockerfile"
	// BuildGeneratedDockerfile builds from a Dockerfile that init writes.
	BuildGeneratedDockerfile ImageBuild = "generated-dockerfile"
	// BuildBuildpacks builds with Spring Boot's Cloud Native Buildpacks
	// (spring-boot:build-image / bootBuildImage): no Dockerfile at all.
	BuildBuildpacks ImageBuild = "buildpacks"
)

// BuildTool is the project's build tool, which decides the commands the
// generated Dockerfile and the buildpacks workflow run.
type BuildTool string

const (
	Maven  BuildTool = "maven"
	Gradle BuildTool = "gradle"
)

// javaVersionPattern guards the one free-text value that lands in both a
// Dockerfile FROM line and a YAML file: a major version number, nothing else.
var javaVersionPattern = regexp.MustCompile(`^[1-9][0-9]?$`)

func validateBuild(p Params) error {
	switch p.ImageBuild {
	case BuildOwnDockerfile:
		return nil
	case BuildGeneratedDockerfile, BuildBuildpacks:
	default:
		return fmt.Errorf("unknown image build %q", p.ImageBuild)
	}
	if p.BuildTool != Maven && p.BuildTool != Gradle {
		return fmt.Errorf("unknown build tool %q (want %q or %q)", p.BuildTool, Maven, Gradle)
	}
	if !javaVersionPattern.MatchString(p.JavaVersion) {
		return fmt.Errorf("java version must be a major version number such as 21, got %q", p.JavaVersion)
	}
	return nil
}

// HasDockerfile reports whether the project already has a Dockerfile.
func HasDockerfile(dir string) bool {
	return fileExists(filepath.Join(dir, "Dockerfile"))
}

// DetectBuildTool finds the project's build tool from its build files.
func DetectBuildTool(dir string) (BuildTool, bool) {
	switch {
	case fileExists(filepath.Join(dir, "pom.xml")) || fileExists(filepath.Join(dir, "mvnw")):
		return Maven, true
	case fileExists(filepath.Join(dir, "build.gradle")) || fileExists(filepath.Join(dir, "build.gradle.kts")) ||
		fileExists(filepath.Join(dir, "gradlew")):
		return Gradle, true
	}
	return "", false
}

var (
	mavenJavaVersion = []*regexp.Regexp{
		regexp.MustCompile(`<java\.version>\s*(\d+)\s*</java\.version>`),
		regexp.MustCompile(`<maven\.compiler\.release>\s*(\d+)\s*</maven\.compiler\.release>`),
		regexp.MustCompile(`<release>\s*(\d+)\s*</release>`),
	}
	gradleJavaVersion = []*regexp.Regexp{
		regexp.MustCompile(`JavaLanguageVersion\.of\(\s*(\d+)\s*\)`),
		regexp.MustCompile(`JavaVersion\.VERSION_(\d+)\b`),
		regexp.MustCompile(`(?:source|target)Compatibility\s*=\s*['"]?(\d+)['"]?`),
	}
)

// DetectJavaVersion reads the Java major version the project compiles for,
// from pom.xml (java.version, maven.compiler.release, release) or the Gradle
// build file (toolchain, JavaVersion.VERSION_n, sourceCompatibility).
func DetectJavaVersion(dir string, tool BuildTool) (string, bool) {
	var files []string
	var patterns []*regexp.Regexp
	switch tool {
	case Maven:
		files, patterns = []string{"pom.xml"}, mavenJavaVersion
	case Gradle:
		files, patterns = []string{"build.gradle.kts", "build.gradle"}, gradleJavaVersion
	default:
		return "", false
	}
	for _, name := range files {
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		for _, pattern := range patterns {
			if m := pattern.FindSubmatch(content); m != nil && javaVersionPattern.Match(m[1]) {
				return string(m[1]), true
			}
		}
	}
	return "", false
}

// nodeBuildMarkers are plugins that download Node during the Maven or Gradle
// build (typically to compile frontend assets such as Tailwind CSS).
var nodeBuildMarkers = []string{
	"frontend-maven-plugin",       // com.github.eirslett, Maven
	"com.github.node-gradle.node", // Gradle node plugin
	"org.siouan.frontend",         // Gradle frontend plugin
}

// DetectNodeBuild reports whether the build downloads and runs Node. The
// Node binaries those plugins fetch need libatomic, which the slim JDK image
// the generated Dockerfile builds on doesn't include.
func DetectNodeBuild(dir string, tool BuildTool) bool {
	var files []string
	switch tool {
	case Maven:
		files = []string{"pom.xml"}
	case Gradle:
		files = []string{"build.gradle.kts", "build.gradle"}
	}
	for _, name := range files {
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		for _, marker := range nodeBuildMarkers {
			if bytes.Contains(content, []byte(marker)) {
				return true
			}
		}
	}
	return false
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
