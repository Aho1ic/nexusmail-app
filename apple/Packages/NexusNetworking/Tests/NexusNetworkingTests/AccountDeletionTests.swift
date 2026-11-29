import Foundation
import Testing
import NexusCore
@testable import NexusNetworking

/// `DELETE /api/control/v1/me` as the Go control plane implements it (internal/control/transport/lifecycle.go).
@Suite("Control API account deletion")
struct ControlAccountDeletionTests {
    private let origin = URL(string: "https://control.nexusmail.example")!
    private let tokens = AuthTokens(
        accessToken: "access-1", refreshToken: "refresh-1", expiresAtMs: 1_800_000_000_000,
        appAccountToken: "11111111-2222-4333-8444-555555555555"
    )
    private let receipt = """
    {"user_id":"usr_1","status":"revoking","access_revoked_at_ms":1800000000000,"purge_after_ms":1802592000000,
     "subscription_notice":"Deleting your account does not cancel your Apple subscription."}
    """

    @Test func deletionPresentsTheAccessTokenAloneAndDecodesTheReceipt() async throws {
        let loader = StubLoader { [receipt] _ in (202, receipt) }
        let control = ControlAuthClient(origin: origin, loader: loader)
        let answer = try await control.deleteAccount(tokens)
        #expect(answer == AccountDeletionReceipt(
            userId: "usr_1", status: "revoking", accessRevokedAtMs: 1_800_000_000_000,
            purgeAfterMs: 1_802_592_000_000,
            subscriptionNotice: "Deleting your account does not cancel your Apple subscription."
        ))
        #expect(loader.requests.count == 1)
        let request = try #require(loader.requests.first)
        #expect(request.httpMethod == "DELETE")
        #expect(request.url?.absoluteString == "https://control.nexusmail.example/api/control/v1/me")
        #expect(request.value(forHTTPHeaderField: "Authorization") == "Bearer access-1")
        // The account is the bearer's: no body is sent, and in particular not the refresh token.
        #expect(request.httpBody == nil)
        #expect(request.value(forHTTPHeaderField: "Content-Type") == nil)
    }

    /// The code from the confirming Sign in with Apple is the body's only field, so the control plane can revoke the
    /// app's Apple authorization; a blank code sends no body at all.
    @Test func theAppleAuthorizationCodeIsTheBodysOnlyField() async throws {
        let loader = StubLoader { [receipt] _ in (202, receipt) }
        let control = ControlAuthClient(origin: origin, loader: loader)
        _ = try await control.deleteAccount(tokens, appleAuthorizationCode: " code-1 ")
        let request = try #require(loader.requests.first)
        let body = try #require(request.httpBody)
        let json = try #require(try JSONSerialization.jsonObject(with: body) as? [String: String])
        #expect(json == ["apple_authorization_code": "code-1"])
        #expect(request.value(forHTTPHeaderField: "Authorization") == "Bearer access-1")

        let blank = StubLoader { [receipt] _ in (202, receipt) }
        _ = try await ControlAuthClient(origin: origin, loader: blank).deleteAccount(tokens, appleAuthorizationCode: "  ")
        #expect(try #require(blank.requests.first).httpBody == nil)
    }

    /// The receipt carries what happened to the Sign in with Apple authorization; an older server's receipt without
    /// the field decodes to nil, and a value this build does not know is kept as not confirmed (R03).
    @Test func theReceiptCarriesTheAppleRevocationOutcome() async throws {
        let cases: [(String?, AppleRevocation?)] = [
            ("revoked", .revoked), ("code_refused", .codeRefused), ("failed", .failed), ("no_code", .noCode),
            ("not_configured", .notConfigured), ("later_value", .unknown("later_value")), (nil, nil),
        ]
        for (value, expected) in cases {
            let field = value.map { #","apple_revocation":"\#($0)""# } ?? ""
            let body = #"{"user_id":"usr_1","status":"revoking","access_revoked_at_ms":1,"purge_after_ms":2,"subscription_notice":"n"\#(field)}"#
            let loader = StubLoader { _ in (202, body) }
            let answer = try await ControlAuthClient(origin: origin, loader: loader).deleteAccount(tokens)
            #expect(answer.appleRevocation == expected)
            #expect((answer.appleRevocation?.isConfirmed ?? false) == (value == "revoked"))
        }
    }

    @Test func aRefusedDeletionKeepsTheControlPlanesStatusAndCode() async throws {
        let refusals: [(status: Int, body: String, code: PlatformErrorCode, requestId: String?)] = [
            (401, #"{"error":{"code":"token_expired","message":"the session is not valid","request_id":"r1"}}"#,
             .tokenExpired, "r1"),
            (403, #"{"error":{"code":"account_restricted","message":"this account is not active","request_id":"r2"}}"#,
             .accountRestricted, "r2"),
            (401, "", .authenticationRequired, nil),
        ]
        for refusal in refusals {
            let loader = StubLoader { _ in (refusal.status, refusal.body) }
            let control = ControlAuthClient(origin: origin, loader: loader)
            do {
                _ = try await control.deleteAccount(tokens)
                Issue.record("HTTP \(refusal.status) was reported as an accepted deletion")
            } catch let error as PlatformError {
                #expect(error.httpStatus == refusal.status)
                #expect(error.code == refusal.code)
                #expect(error.requestId == refusal.requestId)
            }
        }
    }

    /// The caller deletes its session on a receipt, so an acceptance whose receipt cannot be read is an error rather
    /// than a deletion.
    @Test func anAcceptanceWithoutAReadableReceiptIsAnError() async throws {
        for body in ["", "{}", #"{"user_id":"usr_1","status":"revoking"}"#] {
            let loader = StubLoader { _ in (202, body) }
            let control = ControlAuthClient(origin: origin, loader: loader)
            do {
                _ = try await control.deleteAccount(tokens)
                Issue.record("\(body.isEmpty ? "an empty body" : body) was reported as an accepted deletion")
            } catch let error as PlatformError {
                #expect(error.httpStatus == 502)
            }
        }
    }
}
