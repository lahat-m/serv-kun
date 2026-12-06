package scaffold

import "strings"

// buildpacksBuildJob builds the image with Spring Boot's buildpacks — no
// Dockerfile — and pushes it to GHCR as :sha-<commit> and :latest, the same
// tags dockerfileBuildJob produces.
//
// It is filled in with strings.Replacer rather than text/template because
// the GitHub expressions (${{ ... }}) use the same delimiters.
const buildpacksBuildJob = `  build-and-push:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4

      - name: Set up Java
        uses: actions/setup-java@v4
        with:
          distribution: temurin
          java-version: '__JAVA_VERSION__'
          cache: __BUILD_TOOL__

      - name: Log in to GHCR
        uses: docker/login-action@v3
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}

      # No Dockerfile: Spring Boot's buildpacks build the image. If the build
      # file sets its own image name, it overrides the one given here and the
      # docker tag below fails, naming the tag it could not find.
      - name: Build and push the image
        run: |
          set -e
          image="ghcr.io/${GITHUB_REPOSITORY,,}"
__BUILD_COMMAND__
          docker tag "$image:sha-$GITHUB_SHA" "$image:latest"
          docker push "$image:sha-$GITHUB_SHA"
          docker push "$image:latest"

`

const (
	mavenBuildImage = `          chmod +x mvnw
          ./mvnw -B -ntp -DskipTests spring-boot:build-image -Dspring-boot.build-image.imageName="$image:sha-$GITHUB_SHA"`
	gradleBuildImage = `          chmod +x gradlew
          ./gradlew --no-daemon bootBuildImage -x test --imageName="$image:sha-$GITHUB_SHA"`
)

// renderDeployWorkflow returns the deploy workflow for the chosen image build.
func renderDeployWorkflow(p Params) string {
	if p.ImageBuild != BuildBuildpacks {
		return DeployWorkflow
	}
	command := mavenBuildImage
	if p.BuildTool == Gradle {
		command = gradleBuildImage
	}
	job := strings.NewReplacer(
		"__JAVA_VERSION__", p.JavaVersion,
		"__BUILD_TOOL__", string(p.BuildTool),
		"__BUILD_COMMAND__", command,
	).Replace(buildpacksBuildJob)
	return workflowHeader + job + deployJob
}
