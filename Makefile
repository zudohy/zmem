# Convenience wrappers only. The PowerShell scripts are the source of truth and
# nothing in the build or test path requires make or gcc.

.PHONY: bootstrap build check clean

bootstrap:
	powershell -NoProfile -ExecutionPolicy Bypass -File scripts/bootstrap.ps1

build:
	powershell -NoProfile -ExecutionPolicy Bypass -File scripts/release.ps1

check:
	go build ./...
	go vet ./...

clean:
	powershell -NoProfile -Command "Remove-Item -Recurse -Force dist -ErrorAction SilentlyContinue"
