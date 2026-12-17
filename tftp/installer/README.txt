ZTG TFTP

Start ZTGTFTP.exe for the desktop app, or run ztg-tftp.exe help for the CLI.
Microsoft Edge WebView2 Runtime is required for the desktop app.

TFTP has no authentication or encryption. Never use for CUI. ZTG TFTP has
no encrypted mode: where the device supports SCP, SFTP or HTTPS, use a tool
that provides it. Allowlisting is network access control and does not
authenticate a device or user.

FTP mode is for devices that cannot use TFTP. It is cleartext: its one-time
password and every file cross the network unencrypted. Use it only on an
isolated management link, never for CUI, and accept the risk each session.

The MSI installs under Program Files and adds inbound UDP (TFTP) and TCP
(FTP mode) program rules on Domain and Private profiles only. It does not install or start a service.
The portable ZIP changes no firewall settings. Ask your administrator to
permit the app on the intended network if remote devices cannot connect.

Sessions last 60 minutes by default. Closing the app stops its server.
Uploads are opt-in, go to a separate private drop box and never overwrite
or become served automatically. Collected files remain until deleted.

Service configuration, approved-image manifests and Scanner JSON import:
https://github.com/zerotrustgarage/tools/tree/main/tftp

Verify SHA256SUMS.txt and the release's GitHub provenance attestations.
Windows release binaries and MSI are signed by Proudlock Technology LLC.
Unsigned CI builds are for testing only.
