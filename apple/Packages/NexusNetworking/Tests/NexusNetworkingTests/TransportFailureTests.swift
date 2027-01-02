import Foundation
import NexusCore
import Security
import Testing
@testable import NexusNetworking

/// 2026-12-29 (212, 292, 389): a self-hosted gateway whose certificate the device refuses was "the network is fine, but the
/// server does not answer", which is the one thing that was not wrong.
struct TransportFailureTests {
    /// Self-signed, for nas.example.test, valid from 2026-01-01 to 2027-12-01. Its key was thrown away.
    private static let certificate = """
        MIIBvzCCAWWgAwIBAgIURyfxFqhtwUcNw3bp7Kq+PLiQ3eYwCgYIKoZIzj0EAwIwGzEZMBcGA1UEAwwQbmFzLmV4YW1wbGUudGVz\
        dDAeFw0yNjAxMDEwMDAwMDBaFw0yNzEyMDEwMDAwMDBaMBsxGTAXBgNVBAMMEG5hcy5leGFtcGxlLnRlc3QwWTATBgcqhkjOPQIB\
        BggqhkjOPQMBBwNCAAQKRPOSbBdntQq3/w376t48hA7gDNZirt3Rb+bGy+zRS48Zfi4OwK/HL7RBjoF7RhWQ4v4LAx382Jlzjqc/\
        NGG/o4GGMIGDMB0GA1UdDgQWBBQ3RIarIf0IjukOb6GwgcsWm/FhvjAfBgNVHSMEGDAWgBQ3RIarIf0IjukOb6GwgcsWm/FhvjAP\
        BgNVHRMBAf8EBTADAQH/MBsGA1UdEQQUMBKCEG5hcy5leGFtcGxlLnRlc3QwEwYDVR0lBAwwCgYIKwYBBQUHAwEwCgYIKoZIzj0E\
        AwIDSAAwRQIhAI0ypkPucPlYV9CV2KjIm5gsdbyvZcl29Hj0vCmg3skOAiAanpUTvGgmpB4EiGs14xzfy7fstlPSJ59/N3aE+iGB\
        lg==
        """
    private static let valid = Date(timeIntervalSince1970: 1_798_000_000) // 2026-12-23

    /// A CA of the person's own, and what it signed for nas.example.test from 2026-01-01 on: a certificate until 2027-12-01,
    /// one until 2035-12-30, and one until 2027-12-01 with a SHA-1 signature.
    private static let homeCA = """
        MIIBiDCCAS+gAwIBAgIUOuHmZo6DQUc8RlDEuHpWjy+jH14wCgYIKoZIzj0EAwIwEjEQMA4GA1UEAwwHSG9tZSBDQTAeFw0yNjAx\
        MDEwMDAwMDBaFw00NTEyMzEwMDAwMDBaMBIxEDAOBgNVBAMMB0hvbWUgQ0EwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAAR/1ZJ6\
        0N5sMcHQYXaaQvzv6wx2bvcYRKql4UIgVpxPRxmHATlXR3b7aD63e10RZ+qHqlmzOrhiK0le1gWpGzQ5o2MwYTAdBgNVHQ4EFgQU\
        xBVtTDG8W0JibrfAbM6QGzFQemswHwYDVR0jBBgwFoAUxBVtTDG8W0JibrfAbM6QGzFQemswDwYDVR0TAQH/BAUwAwEB/zAOBgNV\
        HQ8BAf8EBAMCAQYwCgYIKoZIzj0EAwIDRwAwRAIgLeoUqRhqr10njo7iTHvPGxtv4GaVuwXKX+Ii1BMudagCIBoMXDLYZwElV85B\
        SIOU/AKgiWJU1V7u93kha3u8G0Tt
        """
    private static let sound = """
        MIIBszCCAVmgAwIBAgIUMHB7fw3lNmOyRRDKeOLDrNIh8J0wCgYIKoZIzj0EAwIwEjEQMA4GA1UEAwwHSG9tZSBDQTAeFw0yNjAx\
        MDEwMDAwMDBaFw0yNzEyMDEwMDAwMDBaMBsxGTAXBgNVBAMMEG5hcy5leGFtcGxlLnRlc3QwWTATBgcqhkjOPQIBBggqhkjOPQMB\
        BwNCAAQfyJkD/1k0CG51ORnuDhfSOXvRZ01hJQ+M09pX2iUSDG3x2nr+XrBHGTH1y/54Q7z7QtuGVstY4FJiESQX65Pxo4GDMIGA\
        MBsGA1UdEQQUMBKCEG5hcy5leGFtcGxlLnRlc3QwEwYDVR0lBAwwCgYIKwYBBQUHAwEwDAYDVR0TAQH/BAIwADAdBgNVHQ4EFgQU\
        qes+c0lswNdEcA7EbUxzOVxQOqowHwYDVR0jBBgwFoAUxBVtTDG8W0JibrfAbM6QGzFQemswCgYIKoZIzj0EAwIDSAAwRQIhAJWG\
        /g+7nE+MxI2+7ZnGZNhg9XPyDxfxC0F5WGdWXYZLAiB927YQ+7+UfinvlhumVpUAFJ7GWJB4OPjtXx9taguVgA==
        """
    private static let tenYears = """
        MIIBszCCAVmgAwIBAgIUMHB7fw3lNmOyRRDKeOLDrNIh8J4wCgYIKoZIzj0EAwIwEjEQMA4GA1UEAwwHSG9tZSBDQTAeFw0yNjAx\
        MDEwMDAwMDBaFw0zNTEyMzAwMDAwMDBaMBsxGTAXBgNVBAMMEG5hcy5leGFtcGxlLnRlc3QwWTATBgcqhkjOPQIBBggqhkjOPQMB\
        BwNCAASH+HgdyZbm5/G34BlDnfYdzvfMMsw3vQSHtnI26dUbXDCGW0DndsUkEC8hBSWXKVlgrDZmyHlUKfTI7KD+zCXno4GDMIGA\
        MBsGA1UdEQQUMBKCEG5hcy5leGFtcGxlLnRlc3QwEwYDVR0lBAwwCgYIKwYBBQUHAwEwDAYDVR0TAQH/BAIwADAdBgNVHQ4EFgQU\
        mMvhN9E+dmYbiiEBtPEJSq+rUQgwHwYDVR0jBBgwFoAUxBVtTDG8W0JibrfAbM6QGzFQemswCgYIKoZIzj0EAwIDSAAwRQIgKNka\
        ITcVFFYwIcHdUjQZWLHxMtIrMWQx7hylz/1Ykt4CIQDgWpDfItDeodUBSIR1zkMYZNvsJIw3RJT/R+6IupgDdw==
        """
    private static let weaklySigned = """
        MIIBsTCCAVigAwIBAgIUMHB7fw3lNmOyRRDKeOLDrNIh8J8wCQYHKoZIzj0EATASMRAwDgYDVQQDDAdIb21lIENBMB4XDTI2MDEw\
        MTAwMDAwMFoXDTI3MTIwMTAwMDAwMFowGzEZMBcGA1UEAwwQbmFzLmV4YW1wbGUudGVzdDBZMBMGByqGSM49AgEGCCqGSM49AwEH\
        A0IABGAhxbKgizYNT+DUMchxN1aDlEk4qn9y6/9XgaLp5UtUjRsePmE4kkFV0f30/msOlypwBNf0ofEH1n7xJA8cpL+jgYMwgYAw\
        GwYDVR0RBBQwEoIQbmFzLmV4YW1wbGUudGVzdDATBgNVHSUEDDAKBggrBgEFBQcDATAMBgNVHRMBAf8EAjAAMB0GA1UdDgQWBBSA\
        ce0A0PXLLVW7zBLvoq6vKjoQFzAfBgNVHSMEGDAWgBTEFW1MMbxbQmJut8BszpAbMVB6azAJBgcqhkjOPQQBA0gAMEUCIQCvQngb\
        djJAqmFVCzMuf3jsPd1zKOGwVTxNr3cvxWrrEAIgCRBhfdnoSlLDm3AscH+sQkWHtiHVyHMIEbo+3XQsx9o=
        """

    /// The server's trust as `URLSession` hands it over: asked for `host`, on `day`, on a device that trusts the certificate or not.
    private func trust(host: String, on day: Date = valid, trusted: Bool = true) throws -> SecTrust {
        try trust(Self.certificate, host: host, on: day, anchor: trusted ? Self.certificate : nil)
    }

    /// The same for a certificate that `anchor` signed, which the device trusts.
    private func trust(_ base64: String, host: String = "nas.example.test", on day: Date = valid, anchor: String?) throws -> SecTrust {
        func certificate(_ base64: String) throws -> SecCertificate {
            let data = try #require(Data(base64Encoded: base64))
            return try #require(SecCertificateCreateWithData(nil, data as CFData))
        }
        var made: SecTrust?
        #expect(SecTrustCreateWithCertificates(try certificate(base64), SecPolicyCreateSSL(true, host as CFString), &made) == errSecSuccess)
        let trust = try #require(made)
        let anchors = try anchor.map { [try certificate($0)] } ?? []
        SecTrustSetAnchorCertificates(trust, anchors as CFArray)
        SecTrustSetNetworkFetchAllowed(trust, false)
        SecTrustSetVerifyDate(trust, day as CFDate)
        return trust
    }

    /// What the client throws when its request ends with `error`.
    private func thrown(_ error: URLError) async throws -> PlatformError {
        let url = URL(string: "https://nas.example.test")!
        let store = InMemoryCredentialStore()
        let client = APIClient(
            session: ProfileSession(profileId: ProfileID(rawValue: "p")), credentialStore: store,
            loader: FailingLoader(error: error)
        )
        return try #require(await #expect(throws: PlatformError.self) { _ = try await client.send(URLRequest(url: url)) })
    }

    private func thrown(_ trust: SecTrust) async throws -> PlatformError {
        try await thrown(URLError(.serverCertificateUntrusted, userInfo: [NSURLErrorFailingURLPeerTrustErrorKey: trust]))
    }

    @Test func aRefusedCertificateSaysWhichOfTheThreeItIs() async throws {
        #expect(SecTrustEvaluateWithError(try trust(host: "nas.example.test"), nil))

        let selfSigned = try await thrown(try trust(host: "nas.example.test", trusted: false))
        #expect(selfSigned.reason == PlatformErrorReason.certificateUntrusted)
        let expired = try await thrown(try trust(host: "nas.example.test", on: Self.valid.addingTimeInterval(3 * 365 * 86_400)))
        #expect(expired.reason == PlatformErrorReason.certificateExpired)
        let early = try await thrown(try trust(host: "nas.example.test", on: Self.valid.addingTimeInterval(-3 * 365 * 86_400)))
        #expect(early.reason == PlatformErrorReason.certificateExpired)
        let otherName = try await thrown(try trust(host: "192.168.1.20"))
        #expect(otherName.reason == PlatformErrorReason.certificateWrongName)

        #expect(Set([selfSigned, expired, otherName].map(\.message)).count == 3)
        for error in [selfSigned, expired, otherName] {
            #expect(error.message.contains("证书"))
            #expect(error.isCertificateFault)
            // Whatever waits and retries on an unreachable server goes on doing so: the certificate may be put right.
            #expect(error.code == .capacityUnavailable && error.isTransient)
        }
    }

    /// A CA that is installed and trusted is not to blame for what the system refuses of any certificate: whoever read so
    /// installed it again, and nothing changed.
    @Test func aCertificateTheSystemDoesNotAcceptIsNoFaultOfItsCA() async throws {
        #expect(SecTrustEvaluateWithError(try trust(Self.sound, anchor: Self.homeCA), nil))
        let unknownCA = try await thrown(try trust(Self.sound, anchor: nil))
        #expect(unknownCA.reason == PlatformErrorReason.certificateUntrusted)
        for certificate in [Self.tenYears, Self.weaklySigned] {
            let error = try await thrown(try trust(certificate, anchor: Self.homeCA))
            #expect(error.reason == PlatformErrorReason.certificateNotAccepted)
            #expect(error.isCertificateFault && error.isTransient)
            #expect(error.message.contains("825") && error.message != unknownCA.message)
        }
    }

    /// An error without the trust still has its code.
    @Test func theCodeAloneSaysItTooAndAnythingElseIsTheNetwork() async throws {
        #expect(try await thrown(URLError(.serverCertificateHasBadDate)).reason == PlatformErrorReason.certificateExpired)
        #expect(try await thrown(URLError(.serverCertificateHasUnknownRoot)).reason == PlatformErrorReason.certificateUntrusted)
        // An old TLS version is refused the same way as a cut line: that is no fault of the certificate.
        for code in [URLError.Code.secureConnectionFailed, .cannotConnectToHost, .timedOut, .notConnectedToInternet] {
            let error = try await thrown(URLError(code))
            #expect(error.reason == nil)
            #expect(error.message == "无法连接服务器，请检查网络后重试。")
        }
    }
}

private struct FailingLoader: HTTPDataLoading {
    let error: URLError
    func data(for request: URLRequest) async throws -> (Data, URLResponse) { throw error }
}
