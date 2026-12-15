"use strict";
// Runs in a CSP sandbox (opaque origin): no storage, no same-origin API calls. Read-only reference.
window.ui = SwaggerUIBundle({
  url: "/openapi.json",
  dom_id: "#swagger-ui",
  layout: "BaseLayout",
  presets: [SwaggerUIBundle.presets.apis],
  deepLinking: true,
  displayOperationId: true,
  filter: true,
  docExpansion: "list",
  defaultModelsExpandDepth: 0,
  tryItOutEnabled: false,
  supportedSubmitMethods: [],
  persistAuthorization: false,
  queryConfigEnabled: false,
  validatorUrl: null,
  // Nothing can be sent from here, so hide Authorize: no one should paste a
  // token into a third-party bundle.
  plugins: [() => ({ wrapComponents: { authorizeBtn: () => () => null, authorizeOperationBtn: () => () => null } })],
});
