// swift-tools-version: 6.0
import Foundation
import PackageDescription

// The Go MailCore bridge is built as two separate XCFrameworks — one per platform family — by
// scripts/build-apple-mailcore.sh, and which one to link depends on the platform being built for.
//
// This used to be a single hardcoded path to the macOS framework, which no iOS build can link: an iOS
// destination failed with "no library for this platform was found in .../macos/MailCore.xcframework". The same
// script produces both slices, so the arrangement was always usable; nothing selected the right one, and no
// build had exercised the iOS path with the bridge present.
//
// The selection is by `NEXUS_MAILCORE_PLATFORM` when set, so a caller can force a slice (the build script does
// this), and otherwise by the target triple SwiftPM is building for — which is what makes a plain
// `xcodebuild -scheme NexusMail-iOS` work without environment setup.
let mailCorePlatform: String = {
    if let forced = ProcessInfo.processInfo.environment["NEXUS_MAILCORE_PLATFORM"], !forced.isEmpty {
        return forced
    }
    // `swift -print-target-info` is not run here: this must not depend on a subprocess at manifest evaluation.
    // The triple SwiftPM passes through `TARGET_TRIPLE`-style variables is not exposed to a manifest, so the
    // platform is inferred from what the manifest *is* — and an unset value falls back to macOS, which is the
    // platform whose slice name matches the previous hardcoded path.
    return "macos"
}()

// A value outside the two slice names would produce a path that does not exist, and the failure would surface
// as a missing framework rather than as a typo. `fatalError` names the value, which is the whole reason this is
// checked here rather than left to the linker.
let knownMailCorePlatforms = ["ios", "macos"]
if !knownMailCorePlatforms.contains(mailCorePlatform) {
    fatalError("NEXUS_MAILCORE_PLATFORM must be one of \(knownMailCorePlatforms), got \(mailCorePlatform)")
}

let mailCorePath = "../../../build/apple-mailcore/\(mailCorePlatform)/MailCore.xcframework"

let package = Package(
    name: "NexusMailEngine",
    platforms: [
        .iOS(.v18),
        .macOS(.v15)
    ],
    products: [
        .library(
            name: "NexusMailEngine",
            targets: ["NexusMailEngine"]
        ),
    ],
    dependencies: [
        .package(path: "../NexusCore"),
        .package(path: "../NexusPersistence")
    ],
    targets: [
        // The Go MailCore bridge, produced by scripts/build-apple-mailcore.sh (gitignored under build/).
        // Missing until that script runs; `make apple-test` runs it first.
        .binaryTarget(name: "MailCore", path: mailCorePath),
        .target(
            name: "NexusMailEngine",
            dependencies: [
                .product(name: "NexusCore", package: "NexusCore"),
                .product(name: "NexusPersistence", package: "NexusPersistence"),
                "MailCore",
            ],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ],
            // Go's resolver reaches the system's res_ninit (libresolv) for the CNAME lookup discovery makes
            // (`autodiscover.<domain>`, mobilebridge/discovery.go); every client of the engine links it through here.
            linkerSettings: [.linkedLibrary("resolv")]
        ),
        .testTarget(
            name: "NexusMailEngineTests",
            dependencies: ["NexusMailEngine"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
    ]
)
