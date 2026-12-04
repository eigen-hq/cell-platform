<#-- The invite (E-79): the person sets a password, then signs in. -->
<html lang="en">
<body style="margin:0;padding:32px 16px;background:#f4f0e9;font:15px/1.5 system-ui,sans-serif;color:#2b2f45">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0"><tr><td align="center">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:480px;background:#ffffff;border:1px solid #e4dccf;border-radius:20px">
<tr><td style="padding:28px">
<p style="margin:0 0 20px;color:#6b6658;font-weight:500">${realmName}</p>
<h1 style="margin:0 0 12px;font-size:26px;line-height:1.15;font-weight:500;letter-spacing:-0.02em">You have an account</h1>
<p style="margin:0 0 20px;color:#6b6658">Your username at ${realmName} is <strong style="color:#2b2f45">${user.username}</strong>. Use the button below to set your password.</p>
<p style="margin:0 0 20px"><a href="${link}" style="display:inline-block;padding:10px 18px;border-radius:12px;background:#2b2f45;color:#ffffff;font-weight:500;text-decoration:none">Set your password</a></p>
<p style="margin:0;color:#8a8578;font-size:13px">The link is valid for ${linkExpirationFormatter(linkExpiration)} and signs in as you: do not pass it on. If you did not expect this mail, ignore it.</p>
</td></tr>
</table>
</td></tr></table>
</body>
</html>
