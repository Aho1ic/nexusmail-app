// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "NexusSync",
    platforms: [
        .iOS(.v18),
        .macOS(.v15)
    ],
    products: [
        .library(
            name: "NexusSync",
            targets: ["NexusSync"]
        ),
    ],
    dependencies: [
        .package(path: "../NexusCore")
    ],
    targets: [
        .target(
            name: "NexusSync",
            dependencies: [.product(name: "NexusCore", package: "NexusCore")],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "NexusSyncTests",
            dependencies: ["NexusSync"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
    ]
)
