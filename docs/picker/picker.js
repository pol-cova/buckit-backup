"use strict";

const config = window.buckitPickerConfig;
const choose = document.getElementById("choose");
const notice = document.getElementById("status");
const folder = document.getElementById("folder");
const result = document.getElementById("result");

function ready(message) {
  notice.textContent = message;
  choose.disabled = false;
}

function showPicker(token) {
  const view = new google.picker.DocsView(google.picker.ViewId.FOLDERS)
    .setIncludeFolders(true)
    .setSelectFolderEnabled(true);

  new google.picker.PickerBuilder()
    .setAppId(config.projectNumber)
    .setDeveloperKey(config.apiKey)
    .setOAuthToken(token)
    .setOrigin(window.location.origin)
    .addView(view)
    .setCallback((data) => {
      switch (data[google.picker.Response.ACTION]) {
        case google.picker.Action.PICKED: {
          const selected = data[google.picker.Response.DOCUMENTS]?.[0];
          const id = selected?.[google.picker.Document.ID];
          if (typeof id !== "string" || !/^[A-Za-z0-9_-]+$/.test(id)) {
            ready("Google did not return a folder ID. Choose a folder and try again.");
            return;
          }
          folder.value = id;
          result.hidden = false;
          folder.select();
          ready("Paste the selected folder ID into Buckit.");
          break;
        }
        case google.picker.Action.CANCEL:
          ready("No folder was selected.");
          break;
      }
    })
    .build()
    .setVisible(true);
}

if (!config?.clientId || !config.apiKey || !/^\d+$/.test(config.projectNumber)) {
  notice.textContent = "The Buckit folder picker has not been configured yet.";
} else if (!window.google?.accounts?.oauth2 || !window.gapi) {
  notice.textContent = "Google Picker could not load. Check your connection or browser settings.";
} else {
  const tokenClient = google.accounts.oauth2.initTokenClient({
    client_id: config.clientId,
    scope: "https://www.googleapis.com/auth/drive.file",
    include_granted_scopes: false,
    callback: (response) => {
      if (response.error || !response.access_token) {
        ready("Google sign-in did not complete. Try again.");
        return;
      }
      try {
        showPicker(response.access_token);
      } catch {
        ready("Google Picker could not open. Try again.");
      }
    },
    error_callback: () => ready("Google sign-in could not open or was closed. Try again."),
  });
  gapi.load("picker", {
    callback: () => ready("Ready to choose a Drive folder."),
    onerror: () => { notice.textContent = "Google Picker could not load."; },
    timeout: 10000,
    ontimeout: () => { notice.textContent = "Google Picker took too long to load. Refresh to try again."; },
  });
  choose.addEventListener("click", () => {
    choose.disabled = true;
    result.hidden = true;
    folder.value = "";
    notice.textContent = "Waiting for Google sign-in…";
    try {
      tokenClient.requestAccessToken({ prompt: "select_account" });
    } catch {
      ready("Google sign-in could not open. Try again.");
    }
  });
}

document.getElementById("copy").addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText(folder.value);
    notice.textContent = "Folder ID copied.";
  } catch {
    folder.select();
    notice.textContent = "Copy the selected folder ID manually.";
  }
});
