import java.util.Properties

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.plugin.compose")
}

val signing = Properties().apply {
    val f = file(System.getenv("DROP_SIGNING") ?: "${System.getProperty("user.home")}/.local/share/drop-keys/signing.properties")
    if (f.exists()) f.inputStream().use { load(it) }
}

android {
    namespace = "me.drop.app"
    compileSdk { version = release(37) { minorApiLevel = 2 } }
    defaultConfig {
        applicationId = "me.drop.app"
        minSdk = 29
        targetSdk = 36
        versionCode = (findProperty("dropVersion") as String? ?: "1").toInt()
        versionName = versionCode.toString()
        buildConfigField("String", "HUB", "\"${findProperty("dropHub") ?: ""}\"")
    }
    buildFeatures { compose = true; buildConfig = true }
    signingConfigs {
        create("own") {
            if (signing.isNotEmpty()) {
                storeFile = file(signing.getProperty("storeFile"))
                storePassword = signing.getProperty("password")
                keyAlias = "drop"
                keyPassword = signing.getProperty("password")
            }
        }
    }
    buildTypes {
        release {
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"))
            if (signing.isNotEmpty()) signingConfig = signingConfigs["own"]
        }
    }
    testOptions { unitTests.isIncludeAndroidResources = true }
}

dependencies {
    implementation(platform("androidx.compose:compose-bom:2026.12.00"))
    implementation("androidx.compose.material3:material3")
    implementation("androidx.activity:activity-compose:1.13.0")
    implementation("androidx.core:core-ktx:1.20.0")
    implementation("com.squareup.okhttp3:okhttp:4.12.0")
    testImplementation("junit:junit:4.13.2")
    testImplementation("org.json:json:20240303")
    testImplementation("org.robolectric:robolectric:4.18.1")
    testImplementation("androidx.compose.ui:ui-test-junit4")
    debugImplementation("androidx.compose.ui:ui-test-manifest")
}

tasks.withType<Test>().configureEach {
    systemProperty("drop.hub", System.getenv("DROP_TEST_HUB") ?: "")
    systemProperty("drop.shots", System.getenv("DROP_SHOTS") ?: "")
    outputs.upToDateWhen { false }
}
