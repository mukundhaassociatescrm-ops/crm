Tax Desk Capture 1.4.6 – GST notice PDF capture

Billing › GST › Notices & orders
  Choose Collect from portal for one client. Desk Capture opens the GST portal using the saved user name and password.
  Type the captcha and sign in. The reader opens View Notices and Orders when the portal route is available. If that URL
  changes, open Services › User Services › View Notices and Orders manually. During a collect run (40 minutes per portal
  tab), the extension sends each visible notice list automatically. It opens each row's read-only View panel, reads its
  PDF links and downloads those PDFs to Chrome's Downloads folder. It also attaches them to the matching notice in
  Billing 1.36.1. It watches for switches to Additional Notices and Orders. Manual browsing shows Send notices + PDFs.

Connect
  In Billing › Settings › GST filing › Desk Capture link, make a capture key. In the extension side panel › Mukundha
  Billing, enter the Billing address and the key (starts with mbc_), then Save & test. Notice PDF linking requires the
  updated Billing source in this package (1.36.1); Billing 1.36.0 does not attach notice PDFs to the notice register.

Read only
  Desk Capture clicks only each row's View action to open the document panel. It never clicks Reply or Submit, and does
  not read or fill the captcha. The portal rows merge into the existing client/reference register, so they do not
  duplicate API notices. Existing office remarks are preserved. Saved PDFs can be downloaded from the notice details
  in Billing.

Install or update
  1. Download and extract the extension ZIP. Open its desk-capture folder in chrome://extensions › Developer mode ›
     Load unpacked (Edge: edge://extensions).
  2. If already installed, replace the files in the existing extension folder and press Reload.
  3. Build and install the accompanying Billing 1.36.1 source update, then reload Billing.
