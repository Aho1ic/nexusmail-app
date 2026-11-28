// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "NexusNetworking",
    platforms: [
        .iOS(.v18),
        .macOS(.v15)
    ],
    products: [
        .library(
            name: "NexusNetworking",
            targets: ["NexusNetworking"]
        ),
    ],
    dependencies: [
        .package(path: "../NexusCore")
    ],
    targets: [
        .target(
            name: "NexusNetworking",
            dependencies: [.product(name: "NexusCore", package: "NexusCore")],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "NexusNetworkingTests",
            dependencies: ["NexusNetworking"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
    ]
)
