<#-- The cell's sign-in pages: the console's look, not the identity
     product's (a sign-in page in another product's look on this domain is
     what browsers flag as phishing). Keycloak's own pages fill the
     sections; this file is only the frame around them. -->
<#macro registrationLayout bodyClass="" displayInfo=false displayMessage=true displayRequiredFields=false>
<!DOCTYPE html>
<html class="${properties.kcHtmlClass!}" lang="${lang}">
<head>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <meta name="robots" content="noindex, nofollow">
    <meta name="color-scheme" content="light dark">
    <title>${title!} - ${realm.displayName!realm.name}</title>
    <link rel="icon" type="image/svg+xml" href="${url.resourcesPath}/img/mark.svg">
    <link rel="preload" href="${url.resourcesPath}/fonts/geist.woff2" as="font" type="font/woff2" crossorigin>
    <#list (properties.styles!"")?split(' ') as style><#if style?has_content>
    <link href="${url.resourcesPath}/${style}" rel="stylesheet">
    </#if></#list>
    <#if scripts??><#list scripts as script>
    <script src="${script}" type="text/javascript"></script>
    </#list></#if>
    <script type="module">
        <#outputformat "JavaScript">
        import { startSessionPolling } from ${(url.resourcesPath + "/js/authChecker.js")?c};
        startSessionPolling(${url.ssoLoginInOtherTabsUrl?c});
        </#outputformat>
    </script>
    <#if authenticationSession??>
    <script type="module">
        <#outputformat "JavaScript">
        import { checkAuthSession } from ${(url.resourcesPath + "/js/authChecker.js")?c};
        checkAuthSession(${authenticationSession.authSessionIdHash?c});
        </#outputformat>
    </script>
    </#if>
</head>
<body class="${bodyClass}" data-page-id="login-${pageId}">
<main class="shell">
    <div class="brand">
        <img class="mark" src="${url.resourcesPath}/img/mark.svg" alt="" width="28" height="28">
        <span>${realm.displayName!realm.name}</span>
    </div>
    <h1 id="kc-page-title"><#nested "header"></h1>
    <#if auth?has_content && auth.showUsername() && !auth.showResetCredentials()>
        <#nested "show-username">
        <div class="who">
            <span class="who-name">${auth.attemptedUsername}</span>
            <a href="${url.loginRestartFlowUrl}" class="who-reset">${msg("cellNotYou")}</a>
        </div>
    </#if>
    <section class="card">
        <#-- App-initiated actions should not see warnings about the action they asked for. -->
        <#if displayMessage && message?has_content && (message.type != 'warning' || !isAppInitiatedAction??)>
            <div class="alert alert-${message.type}" role="<#if message.type = 'error'>alert<#else>status</#if>">
                ${kcSanitize(message.summary)?no_esc}
            </div>
        </#if>

        <#nested "form">

        <#if auth?has_content && auth.showTryAnotherWayLink()>
            <form id="kc-select-try-another-way-form" action="${url.loginAction}" method="post">
                <input type="hidden" name="tryAnotherWay" value="on">
                <button type="submit" class="link">${msg("doTryAnotherWay")}</button>
            </form>
        </#if>

        <#nested "socialProviders">

        <#if displayInfo>
            <div class="info"><#nested "info"></div>
        </#if>
    </section>
    <p class="foot">${msg("cellFoot")}</p>
</main>
</body>
</html>
</#macro>
