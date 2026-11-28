// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "NexusCore",
    platforms: [
        .iOS(.v18),
        .macOS(.v15)
    ],
    products: [
        .library(
            name: "NexusCore",
            targets: ["NexusCore"]
        ),
    ],
    targets: [
        .target(
            name: "NexusCore",
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "NexusCoreTests",
            dependencies: ["NexusCore"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
    ]
)
