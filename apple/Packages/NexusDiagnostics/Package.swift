// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "NexusDiagnostics",
    platforms: [
        .iOS(.v18),
        .macOS(.v15)
    ],
    products: [
        .library(
            name: "NexusDiagnostics",
            targets: ["NexusDiagnostics"]
        ),
    ],
    dependencies: [
        .package(path: "../NexusCore")
    ],
    targets: [
        .target(
            name: "NexusDiagnostics",
            dependencies: [.product(name: "NexusCore", package: "NexusCore")],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "NexusDiagnosticsTests",
            dependencies: ["NexusDiagnostics"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
    ]
)
