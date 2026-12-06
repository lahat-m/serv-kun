package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func paramsFor(build ImageBuild, tool BuildTool) Params {
	p := testParams()
	p.ImageBuild = build
	p.BuildTool = tool
	p.JavaVersion = "25"
	return p
}

func hasFile(files []File, path string) bool {
	for _, f := range files {
		if f.Path == path {
			return true
		}
	}
	return false
}

// Every workflow variant must keep the deploy job's guards: the build job is
// the only part that differs.
func TestEveryWorkflowVariantKeepsTheDeployGuards(t *testing.T) {
	for _, p := range []Params{
		testParams(),
		paramsFor(BuildGeneratedDockerfile, Maven),
		paramsFor(BuildBuildpacks, Maven),
		paramsFor(BuildBuildpacks, Gradle),
	} {
		workflow := renderDeployWorkflow(p)
		for _, want := range []string{
			"name: Build and deploy",
			"branches: [main]",
			"packages: write",
			"Check the deploy secrets are present",
			`cd "${{ secrets.HETZNER_APP_DIR }}"`,
			"sudo serv-kun springboot deploy",
		} {
			if !strings.Contains(workflow, want) {
				t.Errorf("%s/%s workflow is missing %q", p.ImageBuild, p.BuildTool, want)
			}
		}
		if strings.Contains(workflow, "__") {
			t.Errorf("%s/%s workflow has an unreplaced placeholder\n---\n%s", p.ImageBuild, p.BuildTool, workflow)
		}
	}
}

func TestBuildpacksWorkflowNeedsNoDockerfile(t *testing.T) {
	files, err := Generate(paramsFor(BuildBuildpacks, Maven))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	workflow := fileContent(t, files, ".github/workflows/deploy.yml")

	for _, want := range []string{
		"uses: actions/setup-java@v4",
		"java-version: '25'",
		"cache: maven",
		"./mvnw -B -ntp -DskipTests spring-boot:build-image",
		`-Dspring-boot.build-image.imageName="$image:sha-$GITHUB_SHA"`,
		`docker push "$image:sha-$GITHUB_SHA"`,
		`docker push "$image:latest"`,
	} {
		if !strings.Contains(workflow, want) {
			t.Errorf("buildpacks workflow is missing %q", want)
		}
	}
	if strings.Contains(workflow, "build-push-action") {
		t.Error("buildpacks workflow must not build a Dockerfile")
	}
	// set -e first: a failed build must not go on to tag and push.
	run := workflow[strings.Index(workflow, "- name: Build and push the image"):]
	run = run[strings.Index(run, "run: |"):]
	if first := strings.TrimSpace(strings.Split(run, "\n")[1]); first != "set -e" {
		t.Errorf("first line of the build script is %q, want \"set -e\"", first)
	}
	if hasFile(files, "Dockerfile") || hasFile(files, ".dockerignore") {
		t.Error("buildpacks must not generate a Dockerfile")
	}
	if doc := fileContent(t, files, "DEPLOY.md"); !strings.Contains(doc, "buildpacks") {
		t.Error("DEPLOY.md should say the image is built with buildpacks")
	}
}

func TestBuildpacksWorkflowForGradle(t *testing.T) {
	workflow := renderDeployWorkflow(paramsFor(BuildBuildpacks, Gradle))

	for _, want := range []string{"cache: gradle", "./gradlew --no-daemon bootBuildImage -x test", `--imageName="$image:sha-$GITHUB_SHA"`} {
		if !strings.Contains(workflow, want) {
			t.Errorf("gradle buildpacks workflow is missing %q", want)
		}
	}
	if strings.Contains(workflow, "mvnw") {
		t.Error("gradle workflow must not call the Maven wrapper")
	}
}

func TestGeneratedDockerfileForMaven(t *testing.T) {
	files, err := Generate(paramsFor(BuildGeneratedDockerfile, Maven))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	dockerfile := fileContent(t, files, "Dockerfile")

	for _, want := range []string{
		"# syntax=docker/dockerfile:1",
		"FROM eclipse-temurin:25-jdk AS build",
		"COPY . .\nRUN --mount=type=cache,target=/root/.m2 <<'EOF'",
		`sed -i 's/\r$//' mvnw`,
		"./mvnw -B -ntp -DskipTests package",
		"FROM eclipse-temurin:25-jre",
		"USER app",
		"EXPOSE 8080",
		`ENTRYPOINT ["java", "-jar", "/app/app.jar"]`,
	} {
		if !strings.Contains(dockerfile, want) {
			t.Errorf("Dockerfile is missing %q\n---\n%s", want, dockerfile)
		}
	}
	if strings.Contains(dockerfile, "gradlew") {
		t.Error("Maven Dockerfile must not call the Gradle wrapper")
	}
	// The runtime stage must not run as root: setup hands certs/ to the image user.
	if strings.LastIndex(dockerfile, "USER app") < strings.LastIndex(dockerfile, "FROM ") {
		t.Error("USER must be set in the runtime stage")
	}
	ignore := fileContent(t, files, ".dockerignore")
	for _, want := range []string{".env", ".env.*", "certs/", ".git"} {
		if !strings.Contains(ignore, want+"\n") {
			t.Errorf(".dockerignore is missing %q", want)
		}
	}
	if !strings.Contains(fileContent(t, files, ".github/workflows/deploy.yml"), "docker/build-push-action") {
		t.Error("a generated Dockerfile must be built by the Dockerfile workflow")
	}
}

func TestGeneratedDockerfileForGradle(t *testing.T) {
	dockerfile, err := renderDockerfile(paramsFor(BuildGeneratedDockerfile, Gradle))
	if err != nil {
		t.Fatalf("renderDockerfile: %v", err)
	}
	for _, want := range []string{"target=/root/.gradle", "./gradlew --no-daemon bootJar -x test", "! -name '*-plain.jar'"} {
		if !strings.Contains(dockerfile, want) {
			t.Errorf("Gradle Dockerfile is missing %q", want)
		}
	}
	if strings.Contains(dockerfile, "mvnw") {
		t.Error("Gradle Dockerfile must not call the Maven wrapper")
	}
}

func TestOwnDockerfileKeepsTheOriginalWorkflow(t *testing.T) {
	files, err := Generate(paramsFor(BuildOwnDockerfile, ""))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := fileContent(t, files, ".github/workflows/deploy.yml"); got != DeployWorkflow {
		t.Error("own-Dockerfile projects should get the Dockerfile workflow unchanged")
	}
	if hasFile(files, "Dockerfile") {
		t.Error("init must not write a Dockerfile over the project's own")
	}
}

// The Java version lands in a Dockerfile FROM line and in YAML, so anything
// but a version number is refused rather than written.
func TestGenerateRefusesUnsafeOrMissingBuildValues(t *testing.T) {
	bad := []Params{
		func() Params { p := paramsFor(BuildBuildpacks, Maven); p.JavaVersion = "21; rm -rf /"; return p }(),
		func() Params { p := paramsFor(BuildGeneratedDockerfile, Maven); p.JavaVersion = ""; return p }(),
		func() Params { p := paramsFor(BuildBuildpacks, ""); return p }(),
		func() Params { p := paramsFor("kaniko", Maven); return p }(),
	}
	for _, p := range bad {
		if _, err := Generate(p); err == nil {
			t.Errorf("Generate accepted %s/%s/%q", p.ImageBuild, p.BuildTool, p.JavaVersion)
		}
	}
}

func TestDetectBuildToolAndJavaVersion(t *testing.T) {
	write := func(t *testing.T, dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	maven := t.TempDir()
	write(t, maven, "pom.xml", "<project><properties>\n  <java.version>25</java.version>\n</properties></project>")
	if tool, ok := DetectBuildTool(maven); !ok || tool != Maven {
		t.Errorf("DetectBuildTool(maven) = %q, %v", tool, ok)
	}
	if v, ok := DetectJavaVersion(maven, Maven); !ok || v != "25" {
		t.Errorf("DetectJavaVersion(maven) = %q, %v", v, ok)
	}

	gradle := t.TempDir()
	write(t, gradle, "build.gradle.kts", "java {\n  toolchain {\n    languageVersion = JavaLanguageVersion.of(21)\n  }\n}")
	if tool, ok := DetectBuildTool(gradle); !ok || tool != Gradle {
		t.Errorf("DetectBuildTool(gradle) = %q, %v", tool, ok)
	}
	if v, ok := DetectJavaVersion(gradle, Gradle); !ok || v != "21" {
		t.Errorf("DetectJavaVersion(gradle) = %q, %v", v, ok)
	}

	legacy := t.TempDir()
	write(t, legacy, "build.gradle", "sourceCompatibility = '17'")
	if v, ok := DetectJavaVersion(legacy, Gradle); !ok || v != "17" {
		t.Errorf("DetectJavaVersion(sourceCompatibility) = %q, %v", v, ok)
	}

	empty := t.TempDir()
	if _, ok := DetectBuildTool(empty); ok {
		t.Error("DetectBuildTool found a build tool in an empty directory")
	}
	if _, ok := DetectJavaVersion(empty, Maven); ok {
		t.Error("DetectJavaVersion found a version without a pom.xml")
	}
	if HasDockerfile(empty) {
		t.Error("HasDockerfile is true for an empty directory")
	}
	write(t, empty, "Dockerfile", "FROM scratch\n")
	if !HasDockerfile(empty) {
		t.Error("HasDockerfile is false next to a Dockerfile")
	}
}

func TestNodeBuildAddsLibatomicToTheBuildStageOnly(t *testing.T) {
	p := paramsFor(BuildGeneratedDockerfile, Maven)
	plain, err := renderDockerfile(p)
	if err != nil {
		t.Fatalf("renderDockerfile: %v", err)
	}
	if strings.Contains(plain, "libatomic1") || strings.Contains(plain, "apt-get") {
		t.Error("a build without Node must not install anything")
	}

	p.NodeBuild = true
	withNode, err := renderDockerfile(p)
	if err != nil {
		t.Fatalf("renderDockerfile: %v", err)
	}
	install := strings.Index(withNode, "apt-get install -y --no-install-recommends libatomic1")
	if install < 0 {
		t.Fatal("a Node build must install libatomic1")
	}
	if runtime := strings.Index(withNode, "-jre"); install > runtime {
		t.Error("libatomic1 belongs in the build stage, not the runtime image")
	}
}

func TestDetectNodeBuild(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pom.xml"),
		[]byte("<plugin><artifactId>frontend-maven-plugin</artifactId></plugin>"), 0644); err != nil {
		t.Fatal(err)
	}
	if !DetectNodeBuild(dir, Maven) {
		t.Error("frontend-maven-plugin in pom.xml was not detected")
	}
	if DetectNodeBuild(t.TempDir(), Maven) {
		t.Error("a project without a frontend plugin was detected as a Node build")
	}
}
