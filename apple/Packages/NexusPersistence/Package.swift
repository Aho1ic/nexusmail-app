// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "NexusPersistence",
    platforms: [
        .iOS(.v18),
        .macOS(.v15)
    ],
    products: [
        .library(
            name: "NexusPersistence",
            targets: ["NexusPersistence"]
        ),
    ],
    dependencies: [
        .package(path: "../NexusCore")
    ],
    targets: [
        .target(
            name: "NexusPersistence",
            dependencies: [.product(name: "NexusCore", package: "NexusCore")],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
        .testTarget(
            name: "NexusPersistenceTests",
            dependencies: ["NexusPersistence"],
            swiftSettings: [
                .enableUpcomingFeature("StrictConcurrency")
            ]
        ),
    ]
)
