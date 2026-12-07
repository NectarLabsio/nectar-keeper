// Railway Infrastructure as Code for the Nectar keeper.
//
// Replaces railway.toml: Railway retired Config as Code and new services
// cannot opt into it. After `railway link` to the project, preview with
// `railway config plan` and apply with `railway config apply`.
//
// Railway builds the repo's Dockerfile automatically (distroless, non-root,
// ENTRYPOINT /keeper). Secrets are never written here: `preserve()` keeps the
// value set in the dashboard. Full variable reference: docs/OPERATORS.md.
import { defineRailway, github, preserve, project, service, volume } from "railway/iac";

export const partial = "nectar-keeper";

export default defineRailway(() => {
  const state = volume("keeper-state", { sizeMB: 512 });

  const keeper = service("nectar-keeper", {
    source: github("NectarLabsio/nectar-keeper"),
    // 200 from process start until the first cycle is overdue, then 503 if
    // cycles stop completing. Gates each deploy.
    healthcheck: "/healthz",
    healthcheckTimeout: 120,
    // One keeper per operator key: two replicas would race the same account's
    // sequence number.
    replicas: 1,
    volumeMounts: {
      "/data": state,
    },
    env: {
      // Secrets: set in the dashboard, preserved here.
      KEEPER_SECRET: preserve(),
      ALERT_WEBHOOK_URL: preserve(),

      KEEPER_NAME: "keeper-alpha",
      SOROBAN_RPC: "https://soroban-testnet.stellar.org:443",
      HORIZON_URL: "https://horizon-testnet.stellar.org",
      NETWORK_PASSPHRASE: "Test SDF Network ; September 2015",
      REGISTRY_CONTRACT: "CB6U4TRNAMODI5NUP2ZMQNIMCA24VC2YT3ROI4ADYERI4QGWIC24U25L",
      NECTAR_POOL: "CDWWZE7LC77RFBTRAU3DIIAHTOHTC7R47LEGEVO4KMPSXEFBSRUT6XKK",
      NECTAR_LINES: "1",
      USDC_CONTRACT: "CDRSS7TQMBDAQR7COY73LAIQCGZWGCGBHZV5ASVNV7G32PRCDDTYEHKU",
      MIN_PROFIT: "1.02",
      POLL_INTERVAL: "10",
      OPERATOR_BOND: "0",
      BAD_DEBT_MAX_SPEND: "0",
      API_PORT: "8080",
      PORT: "8080",
      BORROWER_CACHE: "/data/borrowers.json",
      // Railway mounts volumes owned by root and the image runs as uid 65532:
      // run as root so the keeper can write BORROWER_CACHE on the volume.
      RAILWAY_RUN_UID: "0",
    },
  });

  return project("nectar", {
    resources: [keeper],
  });
});
