// swift-tools-version: 6.3
import PackageDescription

let package = Package(
    name: "NostrRelayQualification",
    platforms: [.macOS(.v15)],
    dependencies: [
        .package(path: "../nostr-sdk-swift"),
        .package(path: "../swift-nostr"),
        .package(url: "https://github.com/21-DOT-DEV/swift-secp256k1", exact: "0.24.0"),
    ],
    targets: [
        .executableTarget(name: "RelayProbe", dependencies: [
            .product(name: "NostrSDK", package: "nostr-sdk-swift"),
            .product(name: "NostrCore", package: "swift-nostr"),
        ]),
    ]
)
